# ADR 0017: Phase 1 domain, deletion, catalog, incarnation, and revision reconciliation

- **Status:** **NON-NORMATIVE BACKGROUND UNTIL REISSUED. ADR 0019 is the controlling handoff. No section of this ADR is incumbent or approved implementation guidance; ETag v2, generic deletion replacement routes, and blanket incarnation/ABA prevention are withdrawn or HELD.**
- **Date:** 2026-12-22
- **Related requirements (non-exhaustive):** DOM-002, DOM-003, DOM-004, DOM-005, DOM-006, DOM-007, DOM-010, DOM-011, AUTH-003, AUTH-006, AUTH-010, API-001, API-002, API-008, DFF-004, DFF-006, OPS-004, OPS-005, PERF-001–PERF-005
- **Tasks/Evidence:** P1-002, P1-006, P1-010, P2-001, P2-006, P2-007, P2-013, P2-014, and P7-006 are task references only, not specification requirement IDs or completion claims.

> **NON-NORMATIVE BACKGROUND:** ADR 0019 controls. This document is retained only to explain rejected or held alternatives. It must not be cited as incumbent approval for any route, revision rule, incarnation binding, or generator choice.

## 1. P1-006 dependencies and production schema ownership

P1-002 owns the production logical schema, DDL, and migrations, including user-directory and durable audit schemas. P1-006 consumes those migrations; it must not be satisfied by an application table alone. Its internal dependency manifest is:

- `UserDirectory` with `GetByID`, `GetByEmail`, and `GetByExternalIdentity`. Initial Owner designation requires an existing instance-wide user ID. Local-account creation, OIDC linking, sessions, and public identity routes remain in P1-003/P1-004.
- Application, direct-membership, role/grant, and revision-allocator persistence. The initial Owner receives the complete application grant set and no other implicit membership.
- `ApplicationAggregate` and `UnitOfWork` ports naming `UserDirectory`, `MembershipStore`, `RoleGrantStore`, `LanguageStore`, `NamespaceStore`, `EnvironmentStore`, `RevisionAllocator`, `AuditAppender`, and `UnitOfWork`.
- Immutable unique slugs and separate mutable display names. Application slugs are instance-unique; environment/namespace slugs are unique within an application.

`LanguageStore`, `NamespaceStore`, and `EnvironmentStore` are implemented behaviorally in P1-007–P1-009. P1-006 defines their ports and transaction boundaries without prematurely implementing their semantics. Full aggregate assembly and public, instance-administrator-only creation remain P2-013. P1-006 exposes no public creation route and makes no instance-administrator authorization decision. Explicit initial namespaces/environments belong only to the later full creation orchestration; otherwise zero are created.

## 2. DDL is production-owned; deletion fixtures are harness-only

Production migrations are the **sole schema source**. `deletion_fixture_ddl_v1` is a harness-only extraction and must never be embedded, registered, or treated as a production migration. It supplies no task-completion evidence and no early translation semantics.

- **P1-002** owns the production logical schema and migration.
- **P1-010** owns deletion fixtures and must completely revalidate fixture constraints, keys, foreign keys, revision domains, and cascade behavior against that production logical schema on both SQLite and PostgreSQL.

The harness logical relations are `translation_keys` (application/environment/namespace incarnation IDs, literal key, presence revision, environment-local presence) and `translation_values` (key reference, locale, exact bytes or missing marker, value revision). Required fixture checks include uniqueness of `(environment_incarnation_id, namespace_incarnation_id, key)` and `(key_id, locale)`, production-matching foreign keys/cascades, and no locale/key authorization scope.

P1-010 may regenerate `docs/contract/fixtures/deletion/fixture-ddl-v1.json` from production DDL as routine fixture maintenance. Regeneration is not a reverse dependency of P1-002 on P1-010 and does not show that P2-006 is complete. A fixture that has not been completely revalidated against current production DDL is blocked.

## 3. PrepareDeletion / ApplyDeletion contract and phase placement

> **HELD / WITHDRAWN BACKGROUND:** The generic replacement routes and capability rules in this section are not approved. ADR 0019 controls; the existing P2-007 environment-local `deleteTranslation` is preserved. Do not implement this section as written.

P1-010 implements internal `PrepareDeletion` and `ApplyDeletion` ports only; Phase 1 exposes no public deletion route. Public routes remain contract-only until P2-001 supplies shared API-008 and the relevant resource authorization exists.

### 3.1 Routes and tasks

```text
POST /v1/applications/{applicationSlug}/deletion-preparations  operationId prepareDeletion
POST /v1/applications/{applicationSlug}/deletion-applications   operationId applyDeletion
DELETE /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/translations/{translationKey}  operationId deleteTranslation
```

- `prepareDeletion` is target-aware. Translation-key preparation may be exposed in **P2-007** after P2-001/P2-006. Application/environment/namespace/language preparation is deferred to **P7-006**.
- `deleteTranslation` remains the **P2-007 environment-local** apply route and requires `X-I18N-Confirmation`. It uses the same internal primitive and impact token as generic apply.
- Generic `applyDeletion` is only for non-key application/environment/namespace/language targets and is deferred to **P7-006**, after P2-001 and the P2-010/P2-011 clients. It replaces `deleteApplication`, `removeLanguage`, `deleteNamespace`, and `deleteEnvironment` before those routes are exposed.
- The boolean `confirm=true` query is removed everywhere. `revokeApiKey` remains a separate immediate revocation, not a DOM-010 cascade.

The plan owner must preserve this phase placement in route-absence/activation evidence; this ADR does not edit the plan or check any task.

### 3.2 Capability, replay, and retention

Both public mutations require `Idempotency-Key`; apply also requires `X-I18N-Confirmation`. A confirmation token is `c1_` plus exactly 43 unpadded base64url characters from 256 CSPRNG bits, matching `^c1_[A-Za-z0-9_-]{43}$`. Store only `confirmationHash = "sha256:" || SHA256(token UTF-8 bytes)`.

- Capability validity is exactly `preparedAt + 900 seconds`; `now >= expiresAt` is expired.
- Bounded confirmation metadata uses the configured idempotency retention, 400 days by default, with **no approved maximum**.
- Each API-008 record expires from **its own associated ULID timestamp plus configured retention**. Prepare and apply ULIDs are distinct records and do not reset one another's expiry. Capability validity never extends to 400 days, and the withdrawn 3,650-day maximum is not reintroduced.
- Large impact staging expires with the 900-second capability. Authorized retention compaction may remove only a verified prefix after applicable checkpoint/replay checks; cascades never delete audit/retention records directly.

Prepare returns the raw token only on first execution. Replay uses the existing closed `idempotent-replay-v1` summary with **`summary.secretRedacted: true`** and never returns the capability. No additional replay marker is added to v1; a distinct marker requires a properly versioned schema later. Canonical `resultExpired` is unchanged by ADR 0018.

### 3.3 Exact schemas and impact hash

The API-contract agent must publish:

- `deletion-target-v1.schema.json`: closed `type` discriminator `application`, `environment`, `namespace`, `language`, or `translation-key`, with required fields `application`; `application+environment`; `application+namespace`; `application+locale`; and `application+environment+namespace+key`, respectively. Route and body application slugs must match.
- `deletion-preparation-request-v1.schema.json`: required `target`.
- `deletion-application-request-v1.schema.json`: required `target` and `impactHash`.
- `deletion-impact-v1.schema.json`: complete impact representation below.
- `deletion-preparation-v1.schema.json`: first-response `confirmationToken` versus the existing closed replay summary with `summary.secretRedacted`.
- `deletion-confirmation-record-v1.schema.json`: hashed capability and revision/incarnation bindings.

`impactHash` is SHA-256 over CJSONv1 of the complete `deletion-impact` object excluding only `impactHash`. Required content is:

- `schemaVersion: 1`, `kind: "deletion-impact"`, `target`, `applicationIncarnationId`, and `targetIncarnationId`.
- `revisions` with `structureRevision`, `accessRevision`, `exportStructureHash`, `environmentOrderHash`, and `content`. `content` is sorted by `environmentIncarnationId` then `namespaceIncarnationId`; each entry has those IDs and `contentRevision`. Empty arrays are allowed.
- `counts` with required nonnegative integer fields `applications`, `environments`, `namespaces`, `languages`, `keys`, `presentValues`, `missingValues`, `memberships`, `roles`, `apiKeys`, and `grantReferences`.
- `grantRevocations`, sorted by `grantId`, with `grantId`, `scopeType`, `scopeSlug`, and `scopeIncarnationId`. `scopeType` is only `application`, `environment`, or `namespace`.
- `resultingEnvironmentOrderHash`, required nullable SHA-256: the post-deletion hash for environment deletion and null for other target types.

The confirmation record repeats `confirmationHash`, `impactHash`, both incarnation IDs, `structureRevision`, `accessRevision`, `environmentOrderHash`, bound `content`, `subject`, `operation`, `applicationScope`, `preparedAt`, `expiresAt`, and `status`. Apply recomputes impact and every bound revision in one transaction. Current-impact differences return 409 `confirmation_stale`; client hash mismatch returns 409 `confirmation_mismatch`; expiry returns 409 `confirmation_expired`; malformed/unknown tokens return 400 `invalid_confirmation`. Completed matching API-008 lookup precedes these checks.

## 4. Cascade, retention, grant, and audit rules

- Application deletion cascades only within that application incarnation. Instance users and instance-administrator capabilities remain. Application memberships, roles, API keys, and grants are removed or revoked as appropriate; later creation requires a new explicit initial Owner.
- Environment deletion removes only that environment and re-links order without copying. Namespace/language deletion cascades across every current environment. Key deletion is environment-local.
- Default-source language preparation fails with 409 `resource_conflict` until another source is assigned. Last-owner protection is independent.
- Audit, idempotency, confirmation, and old-incarnation metadata are never deleted directly by cascades and never become old/new value history. Only authorized retention compaction may remove a verified prefix after checkpoint/HMAC and replay checks; it must not remove records required by active capabilities or replay. **Revision-domain rows and tombstones are excluded from all compaction**, not merely from cascades.
- Grant revocation uses **direct references to deleted scopes**:
  - Language and translation-key deletion revoke zero grants because AUTH-003 has no locale or individual-key scope.
  - Namespace deletion revokes only direct namespace grants; environment/application grants remain for remaining descendants.
  - Environment deletion revokes only direct environment grants; application grants remain for remaining environments.
  - Application deletion revokes all grants within that application incarnation, including descendants. Instance grants and unrelated applications are untouched.
  - Roles, API keys, and memberships are not deleted merely because a namespace, environment, or language was deleted. Empty roles are not automatically removed.

Audit actions are narrow:

- `deletion.prepared` records successful impact preparation/token issue.
- `deletion.applied` records successful atomic commit.
- `deletion.rejected` records only an **authenticated, schema-valid, target-resolved execution attempt that reached deletion domain evaluation after impact computation** and was then rejected. Required fields are `actor`, `operation`, `applicationScope`, `applicationIncarnationId`, `targetIncarnationId`, `requestId`, `idempotencyKey`, `reasonCode`, `impactHash`, `structureRevision`, `accessRevision`, `environmentOrderHash`, `content`, `counts`, and `confirmationHash` (never the raw token).

Malformed JSON/schema, invalid ULIDs, unauthenticated requests, unknown routes/targets, and failures before impact computation are pre-execution events and must not be written as `deletion.rejected`. Permission failures before impact computation are also excluded to avoid leaking impact metadata; they may use separate non-deletion security telemetry. Large cascades use one parent event and counts.

## 5. Catalog-owned mappings and application-scoped provider invalidation

`language-input-v1.schema.json` contains only `locale`, `displayName`, required boolean `custom`, and optional `catalogVersion`; it must not contain `googleTranslateCode`. `LanguageUpdate` contains only `displayName`.

`language-v1.schema.json` requires `locale`, `displayName`, `custom`, nullable `googleTranslateCode`, `autoTranslationSupported`, nullable `catalogVersion`, `position`, `structureRevision`, and nullable `warning`.

- `custom: false` resolves only the immutable versioned catalog. Missing entries return 400 `language_not_in_catalog`; version mismatch returns 409 `catalog_version_conflict`.
- `custom: true` with an exact catalog locale returns 400 `locale_use_catalog_entry`. Other custom tags store `googleTranslateCode: null`, `catalogVersion: null`, `autoTranslationSupported: false`, and a nonnull warning. No base-language mapping is inferred.
- Existing applications retain immutable catalog-versioned mapping snapshots. Catalog rebase changes `providerConfigHash` and aborts bound jobs but does not independently change DOM-011 structure/content revisions or export-structure hash.
- Provider-configuration domain keys include `applicationIncarnationId`. Catalog/provider invalidation is application-scoped: a rebase or credential change invalidates only jobs/capabilities bound to that application incarnation, never unrelated applications. Two-application isolation tests are required.
- Any input/update carrying `googleTranslateCode` is rejected as an unknown field, with 400 `language_mapping_immutable` preferred for a specific error.

All resource and parameter schemas must reference common `slug`, `locale`, `translationKey`, `revision`, `sha256`, `timestamp`, and `ulid` definitions, not `minLength` only. Add common `keyPrefix` (`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`, maximum 255), `incarnationId`, `nullableRevision`, `nullableSha256`, and `nullableTimestamp`. Nullable fields must be present with null where required.

## 6. Revision and no-op rules

> **HELD / NON-NORMATIVE BACKGROUND:** This section and all of section 7 are not incumbent rules. They require a complete revision-domain key table and plan phase/DEP placement before any reissue. Do not implement them from this ADR.

| Class | Actual-change rule | Explicit non-effects |
|---|---|---|
| Per-value revision | Increment only when exact bytes or missing/present state changes. Missing → `""` and `""` → missing are changes; identical bytes are no-op. | No increment for identical writes, display metadata, grants, or structure-only changes. Allocation is conditional on section 7's domain/tombstone design. |
| `metadataRevision` | Increment for actual mutable display metadata change. | Not in export vectors; identical metadata, content, and access changes do not increment it. |
| `accessRevision` | Increment for membership, role, grant, API-key scope/revocation, or incarnation changes. Invalidates authorization caches and deletion impact hashes. | Last-used telemetry and display metadata do not increment it; not in export vectors. |
| `structureRevision` | Increment only for namespace-set, ordered-language/default-source, or environment-order changes under DOM-011. | Display names, catalog mappings, credentials, and grants do not increment it. |
| Environment/namespace `contentRevision` | Increment once per committed operation for actual key-presence or present-value changes in that scope. | Identical writes and structure-only shells do not increment it. Other applications and unaffected scopes do not increment. |
| `exportStructureHash` | Change only when ordered locale list or namespace set changes. | Environment order, display metadata, access, provider configuration, content bytes, and incarnation do not change it. |
| `environmentOrderHash` | SHA-256 of CJSON `{schemaVersion:1,kind:"environment-order",environments:[{slug,incarnationId},...]}` in linear order. | Used by copy/deletion receipts, not as a direct content-export ETag input. |
| `providerConfigHash` / `placeholderPolicyHash` | Change for provider credential/model/catalog-mapping and placeholder-policy changes respectively. | Abort bound TR-005 jobs but do not independently change DOM-011 revisions or export-structure hash. |

Adding a namespace or locale with only empty/missing shells changes structure revision and export-structure hash, not content revision. Removing a locale increments content revision only where present values, including empty strings, are removed; an all-null locale causes no content-revision change. Namespace deletion increments content revision only where key presence, including an all-null key, is removed. Environment deletion leaves other environments' content revisions unchanged.

Audit and idempotency metadata writes never increment domain revisions. Identical single-value/bulk writes emit no content event. Successful copy/exact-replace apply emits exactly one `environment-replaced` event as DFF-006 requires, even when `noop: true`; that event has zero change counts and unchanged content/structure revisions but advances realtime sequence. Zero-result auto-translation jobs emit no value events.

## 7. Incarnation and ABA prevention is conditional, not claimed

Fresh ULID `incarnationId` values may identify resource incarnations, but **blanket ABA prevention is withdrawn** until all of the following exist and pass on both databases.

### 7.1 Required revision-domain key table

The production logical schema must define at least these domains and unique keys:

| Domain | Required key and values |
|---|---|
| `application_revision_domain` | `(application_slug, application_incarnation_id)` with `structureRevision`, `accessRevision`, `metadataRevision`, `catalogVersion`, and `providerConfigHash`. |
| `environment_revision_domain` | `(application_slug, environment_incarnation_id)` with `environmentSlug` and environment `contentRevision`. |
| `environment_namespace_revision_domain` | `(application_slug, environment_incarnation_id, namespace_incarnation_id)` with `namespaceSlug` and environment-namespace `contentRevision`. |
| `value_revision_domain` | `(application_slug, environment_incarnation_id, namespace_incarnation_id, translation_key, locale)` with `valueRevision` and tombstone/incarnation metadata. This covers every value cell `(environment, namespace, key, locale)`. |
| `realtime_sequence_domain` | `(application_slug)` with the per-application realtime sequence high-water mark. |

Allocation must be atomic in the same transaction as the mutation, using a unique-domain-key update/insert that increments and returns the high-water value (or an equivalent database-enforced allocator). A read-then-write allocator outside the transaction is prohibited. Concurrent allocation tests must prove uniqueness and monotonicity.

### 7.2 Tombstones, retention, and restore

Revision-domain rows and tombstones are outside resource cascades and **all compaction**. They contain domain keys/high-water marks/incarnation metadata, not old/new translation values. No compaction job may delete them. Any future tombstone-expiry proposal requires a superseding ADR and proof that ABA and active-replay requirements remain satisfied; the current no-maximum retention rule does not authorize their removal.

Backup and restore include every revision domain and tombstone. Restore verification must compare high-water marks before allowing new writes; allocation after restore must exceed the restored mark. Restore must not reset a domain to zero or reuse an old capability/ETag.

### 7.3 Bindings and export-incarnation hash

Receipts, confirmations, idempotency target hashes, outbox events, and value-revision domains bind all relevant incarnation IDs. An old capability returns 409 `resource_incarnation_conflict` and cannot mutate a replacement. Completed API-008 replay returns only the original incarnation's summary.

For exports, the alternative to binding every ID separately is an `exportIncarnationHash` included in the **actual canonical body** at the next closed schema version:

```json
{
  "schemaVersion": 1,
  "kind": "export-incarnation",
  "application": {"slug": "<slug>", "incarnationId": "<ULID>"},
  "environment": {"slug": "<slug>", "incarnationId": "<ULID>"},
  "locales": [{"locale": "<tag>", "incarnationId": "<ULID>"}],
  "namespaces": [{"slug": "<slug>", "incarnationId": "<ULID>"}]
}
```

Locales remain in application order and namespaces in ascending slug order. `exportIncarnationHash` is SHA-256 over that CJSON object. Adding it to a closed export body requires a schema-version increment and regenerated fixtures; it must not be added silently to v1.

### 7.4 Required proof before any ABA claim

Implement and pass at least:

- `same_slug_recreation_never_reuses_revision_or_capability`
- `empty_shell_recreation_allocates_fresh_incarnation_and_revision_domain`
- `old_capability_cannot_mutate_new_incarnation`
- `old_etag_does_not_validate_new_incarnation_bytes`
- `two_applications_isolate_revisions_catalog_provider_and_capabilities`
- concurrent atomic-allocation, tombstone-compaction, and backup/restore high-water tests.

Until those artifacts and tests exist, no ADR, fixture, or acceptance manifest may claim that incarnation/ABA prevention is complete.

## 8. Strong exact-byte ETags; ETag v2 is withdrawn

> **HISTORICAL BACKGROUND ONLY:** The active exact-byte algorithm v1 rule is independently stated in ADR 0009 and ADR 0019. Projected ETag v2 and withdrawn fixtures are not evidence.

ETag v2 and its projected target-incarnation hash input are **withdrawn**. Strong validators must represent the actual bytes; a projected hash must never be used as a strong validator for different bytes.

The exact-byte algorithm remains algorithm v1:

```json
{
  "schemaVersion": 1,
  "kind": "export-etag",
  "exportSchemaVersion": "<actual canonical export schema version>",
  "target": {
    "application": "<slug>",
    "environment": "<slug>",
    "namespace": "<slug or null>"
  },
  "format": "<canonical-json | canonical-ndjson | locale-json>",
  "contentRevision": "<decimal string>",
  "exportStructureHash": "sha256:<hex>",
  "representationSha256": "sha256:<hex>"
}
```

The identifier is `v1-` plus SHA-256 hex of that object. `representationSha256` covers the **actual uncompressed response bytes**, including embedded `structureRevision`, any versioned `exportIncarnationHash`, and NDJSON LF bytes. Uncompressed responses emit a strong `"v1-<hex>"`; gzip emits the corresponding `W/"v1-<hex>"` and `Vary: Accept-Encoding`. Conditional GET/HEAD uses HTTP weak comparison.

Environment-only reorder **may change the ETag**. Generate the actual body with the new `structureRevision`; its representation hash and ETag differ even though `exportStructureHash` is unchanged and structure revision is not a direct input field. A conditional GET with the old validator returns **200 with the new body**, not a stale-body 304. A request with the new current validator may return 304. API-002's “need not change” is not a stability guarantee.

Incarnation coherence comes from the revision-domain/tombstone design and the versioned `exportIncarnationHash` in actual bytes, not from projected v2 fields. `Application-Incarnation-Id`, `Environment-Incarnation-Id`, and namespace-scoped `Namespace-Incarnation-Id` headers may describe the snapshot but do not replace exact-byte hashing. Whole-environment responses omit the namespace header.

The environment-reorder golden must use a body with `structureRevision: "8"`, expect a different representation hash and ETag, and expect 200 for the old validator; a separate request with the new validator may return 304. Withdrawn v2 fixtures must not be retained as evidence.

## 9. Benchmark profile remains normative

> **HISTORICAL BACKGROUND ONLY:** ADR 0015 and ADR 0019 carry the active profile-authority ruling. This section does not reopen profile selection or approve the root generator.

ADR 0015 and `docs/contract/benchmark-profile-v1.json` **remain normative**. This section does not reopen profile selection. The root generator, tests, catalog, and fingerprints must conform to that profile or remain blocked. A different dataset requires an explicit superseding ADR and compatibility amendment; the API-contract agent must not change the profile unilaterally.

The observed conflicts are:

| Topic | Normative ADR 0015/profile | Current root generator |
|---|---|---|
| Seed | String `i18n-reference-v1|2026-12-21|0x5eedc0de` | `uint64 0x5EED1234ABCD5678` |
| Derivation | Coordinate-string SHA-256 digest bytes | Domain-separated SHA-256 followed by SplitMix64 |
| Value lengths | Ranges 32–1023 with 60/25/10/4/1 percent buckets | Exact 8/16/32/64/128/256/512/1024 bytes with weights 1/2/4/6/4/2/1/1 |
| Key lengths | Ranges 8–96 with 70/20/8/2 percent buckets | Exact 12/16/24/32/48/64/96/128/255 with weights 1/2/4/4/3/2/1/1/1 |
| Slugs | `app00`, named environments, `ns000` | `app-00`, `env-00`, `ns-00` |
| Locales | `en,de,fr,es,it,pt-BR,nl,pl,sv,da,fi,nb,cs,tr,ar,he,hi,ja,ko,zh-CN` | `en,en-GB,de,fr,es,it,pt,pt-BR,nl,pl,sv,da,fi,nb,cs,sk,hu,ro,ja,zh` |
| Key derivation | Logical-ordinal base36 suffix | Per-namespace fixed-width key index and different alphabet |

The root's `en-GB` and `zh` are absent from the current predefined catalog; generator/catalog owners must conform or remain blocked. Do not average results across generators or weaken any target.

The sustained offered run performs exactly **36,000 writes** (`3600 × 1000 × 1%`), not 3.6 million and not full 20-million-coordinate coverage. Write ordinals `0..35999` map deterministically in mixed-radix order across the full coordinate space with no repeats during the offered run. All 20 locales must appear in that sequence, and actual coordinate/per-locale coverage is published separately. This does not change PERF-002's mix or any target. The API owner should use the matching `writeTargetAssignment` and `writeCoverage` wording recorded in ADR 0015.

## 10. Required handoff artifacts and traceability

The API-contract agent must update OpenAPI and ADR 0010 together; add the schemas named above; register `locale_use_catalog_entry`, `language_not_in_catalog`, `catalog_version_conflict`, `language_mapping_immutable`, `confirmation_expired`, `confirmation_stale`, `confirmation_mismatch`, and `resource_incarnation_conflict`; and add golden tests for impact hashing, capability states/replay, every cascade/grant rule, custom/catalog collisions, no-op and structure-only revisions, exact-byte reorder ETags, and the required incarnation/ABA cases.

Task and requirement references remain separate. Affected tasks are P1-002 (production logical schema), P1-006 (aggregate primitives), P1-010 (fixture owner), P2-001 (shared API-008), P2-006 (translation semantics), P2-007 (environment-local delete), P2-013 (public creation), P2-014 (structure authorization), and P7-006 (cascading workflows). No route may be exposed before its phase and P2-001 prerequisite, and no fixture may be used as task-completion evidence.
