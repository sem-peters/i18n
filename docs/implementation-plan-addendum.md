# Implementation Plan Addendum — Controlling Rules

**Date:** 2026-12-22  
**Status:** Plan-only coordination rules. No task or requirement is complete and no checkbox is changed.  
**Authority:** ADR-0019 controls where earlier material conflicts. The plan's task `REQ`/`DEP` fields and the specification remain the work catalog; this addendum does not approve a held route or algorithm.

## 1. Coordinator authority and HELD decisions

- **ADR-0019 is controlling. ADR-0017 is non-normative background until reissued** and supplies no implementation authority.
- Generic deletion routes and incomplete revision-domain/incarnation/ABA rules are **HELD by coordinator decision**, despite their background phase placement. They are not implementation inputs or evidence until a complete approved design and explicit phase/DEP placement exist; no ABA-prevention claim is made.
- The existing **P2-007 environment-local `deleteTranslation`** flows (`deleteTranslationKey`/`deleteTranslationValue`, ratified from the contract-only placeholder `deleteTranslation` by P2-009/ADR-0036 — **ratified by coordinator decision in the P2-009 round-1 review**) and their phase are preserved. Existing P7-006 deletion workflows remain assigned; no generic replacement route is added.

## 2. Active API, retention, and presence rules

- **Exact-byte ETag algorithm v1:** ADR-0019 section 5 hashes the actual response bytes for strong validators, with corresponding weak gzip validators and `Vary: Accept-Encoding`. Environment reorder **MAY change ETag**. An old validator receives **200 with the new coherent body/revision**; the current validator may receive **304**. Body, validators, and revision headers must describe one snapshot. Withdrawn v2 fixtures are not evidence.
- **Canonical machine field:** ADR-0018's mapping is mandatory. Canonical JSON/NDJSON, OpenAPI, generated types, and stable CLI JSON/NDJSON use **`resultExpired`**; snake-case is not a machine alias. Error codes retain their separate registry spelling.
- **Retention:** idempotency and audit metadata have a 400-day minimum/default, job results 30 days, and realtime replay 7 days. Configuration may only lengthen these periods: **no maximum** is approved, and a valid **4,000-day** configuration must be accepted. Require `idempotencySeconds >= jobResultSeconds` (equality is valid), use exact `now >= expiry` boundaries, and give the idempotency **410** precedence when the job-result and idempotency instants are equal. Preview-receipt validity remains fixed at 15 minutes/900 seconds.
- **Presence is ephemeral:** remove it on disconnect/expiry; retention configuration does not apply to presence.

## 3. Required recovery and no-op behavior

- Idempotency records use `running`, `completed`, `recovery_required`, and `aborted`; recovery never automatically returns to `running` or starts new provider/write work. Sessions use `active`, `rotated`, `revoked`, and `expired`; bootstrap credentials use `issued`, `consumed`, `rotated`, `revoked`, and `expired`; outbox records use `pending`, `published`, and `compacted`.
- Credential consumption, recovery rotation, relevant session revocation, and the minimal durable audit append commit before success is returned. P1-005 owns the early durable `AuditAppender` and identity integration; P1-002 owns only production DDL/migrations and the audit schema.
- A no-op copy/exact-replace apply still emits exactly one `environment-replaced` event with `noop: true`, zero change counts, unchanged content/structure revisions, and an advanced realtime sequence. Ordinary identical single-value writes and zero-result auto-translation jobs emit no value event.

## 4. Normative benchmark profile and identity

ADR-0015 and `docs/contract/benchmark-profile-v1.json` remain normative (with ADR-0020's narrow offered-load mechanics supersession). The final profile identity is:

- Profile SHA-256: **`1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`**.
- Operation/first-1,000 digest: **`2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`** (1,000 lines / 28,430 bytes).

The corrected offered-load totals are **3,600,000 requests** (360,000 per subject), **3,420,000 namespace reads** (342,000 per subject; ordinals `0..3,419,999`), **144,000 metadata reads** (14,400 per subject; ordinals `0..143,999`), and **36,000 writes** (3,600 per subject; ordinals `0..35,999`). Each 1,000-request superblock contains 950/40/10 namespace/metadata/write operations overall and 95/4/1 per subject.

Write ordinals use deterministic mixed-radix mapping with **no repeats**, and **all 20 locales** are represented. Publish actual coordinate and per-locale coverage separately; never claim full 20,000,000-coordinate coverage.

## 5. ADR-0018 configuration and stack status

Strict loaders recognize canonical `I18N_HTTP__ADDR` and `I18N_DATABASE__DSN` plus only the documented aliases (including `I18N_HTTP_ADDR`, `I18N_POSTGRES_DSN`, and `I18N_POSTGRES_URL`) before unknown-variable rejection. Differing canonical/alias values are startup conflicts; identical aliases warn. `POSTGRES_DSN` is harness-only, and the reserved `I18N_CONFORMANCE_`/`I18N_DATASET_` partitions are not merged into production configuration.

YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 are **selected/approved for named consumers, adoption pending and not currently present in `go.mod`**; Phase 1 consumers must add real imports and tidy. OIDC v3.22.0 and JWT v5.4.0 are likewise selected with adoption pending. PostgreSQL 16.10 is a verified local reference image/tools only, not backup/restore or clean-node certification.

## 6. Plan ownership and traceability boundaries

- P1-003/P1-004 define identity action contracts and fixtures, not durable emission before P1-005. P1-006 uses P1-003 users and remains internal application/membership/grant/naming/revision persistence; P2-013 owns full aggregate orchestration after P1-007/P1-008/P1-009.
- P2-006 uses P1-002 production migrations, not P1-010. P1-010 fixtures must be extracted and completely revalidated against current production DDL on both databases before use; fixtures never count as production or completion evidence.
- P2-001 owns public logout activation and ADR-0018's narrow post-`self_logout` replay. P2-011 retains DEP `P1-004, P2-004, P2-009` and CLI-only identity behavior. P2-012 depends on P2-009 and P1-005.
- Owned REQ contributions are limited to the assigned links, including OPS-004 on P2-003/P7-006/P7-008 and API-001/AUTH-003/DOM-011 on P7-006. `REQ` contains requirement IDs or `none`; explicit `SCOPE` fields are expanded into the generated requirement-ID manifest, never treated as wholesale requirement catalogs. Scope-only links do not mask missing direct coverage.

## 7. Deletion audit and direct-reference grants

`deletion.rejected` is recorded only for an authenticated, schema-valid, target-resolved execution attempt that reaches deletion domain evaluation **after impact computation** and is then rejected; earlier failures follow the security/error path. Cascades do not delete audit or other retention-governed records.

The direct-reference grant matrix applies: language and translation-key deletion revoke zero grants; namespace deletion revokes only direct namespace grants; environment deletion revokes only direct environment grants; application deletion revokes all grants within that application, leaving instance grants and unrelated applications untouched. Roles, API keys, and memberships are not deleted merely because a namespace, environment, or language is deleted, and empty roles are not automatically removed.

## 8. Sole remaining contract blocker

**CLT-005 device/token contract:** the exact CLI OIDC device/token endpoint and state-machine contract, including routes/operationIds, transitions, expiry/retry behavior, refresh/revocation interaction, and API-008 exemption/idempotency mapping, is not fully assigned. Only the affected P2-011 CLT-005 device/token flows remain blocked pending a complete public contract. Native builds and unrelated translation commands are not blocked; this addendum assigns no server identity task or route.

## 9. Phase 1 coherence boundaries (plan-only)

- This remediation changes done/verify and coordination text only: task count remains **102**, requirement count **78**, and explicit DEP edges **244**. No task, REQ, or DEP field changed, and no P1-005 edge was added to P1-010. P1-010 supplies audit hooks/fixtures, not durable append; P1-005 remains the early durable appender owner, later P7-006 producer integration uses the existing implicit phase gates, and P7-003 remains separate verification.
- P1-007 owns basic catalog/add/order/source mechanics only. Confirmed removal and source-language deletion protection belong to P1-010/DOM-010, with integrated acceptance in P7-006; no reverse dependency is introduced. P1-008 owns namespace primitives and a pure virtual/physical shell projection contract. P1-009 owns integrated current/future physical-shell acceptance using those contracts.
- Namespace-set or ordered-locale-list changes increment `structureRevision` and change `exportStructureHash`. Default-source-only changes increment `structureRevision` without changing `exportStructureHash`. Environment-only creation/reorder changes increment `structureRevision` but leave `exportStructureHash` unchanged. Empty-shell projection/creation changes no `contentRevision` or translation values; shells contain missing values, not empty strings.
- P1-009/P1-010 acceptance is limited to structure-only/empty-shell fixtures. P2-006 owns translation-aware storage deletion/revision effects, P2-007 owns integrated environment-local translation DELETE acceptance, and P7-006 owns integrated application/environment/namespace/language cascades and approved public DELETE activation. No Phase 1 translation semantics or integrated deletion evidence is claimed.
- P1-005 persists the instance-administrator marker as data only; P2-001 enforces it. P1-006 uses an identity-agnostic existing-user lookup port. P1-003 Phase 1 mode tests are transport-policy-only. P1-002 owns physical production DDL/migrations and audit schema, not appender behavior or translation/deletion semantics.
- P2-014 activates non-DELETE structure endpoints only. Existing P2-007 environment-local delete is preserved; P7-006 owns later approved resource DELETE activation after existing implicit phase gates, so no additional direct DEP edge is required.
- Generic deletion routes, `c1_` confirmation tokens, incarnation bindings, and ABA prevention remain **HELD**. The internal deletion confirmation design requires separate coordinator/ADR approval and is not implemented or approved here. ADR-0019 authority and the section 4 benchmark profile identities are unchanged. These are planning boundaries, not Phase 1 implementation or evidence.

## 10. Coordinator ruling references (ADR publication pending)

- **ADR-0022 — benchmark distribution clarification:** **Share** means **nominal residue-band width** only; exact uniform-byte probabilities are published separately. The current dataset, profile SHA-256 `1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`, and operation digest `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc` are unchanged. No generator/profile change is authorized or made.
- **ADR-0023 — Phase 1 internal revision/deletion supplement:** slug-keyed transactional revision domains and actual-change rules are approved **only internally**. P1-010 remains structure-only/empty-shell impact/internal confirmation hook/audit-hook fixtures with **no durable append and no new P1-005 DEP**. Public generic deletion routes, `c1_`, incarnation, and ABA remain **HELD**; durable deletion integration remains **P7-006**. This limited internal approval does not lift section 9's separate confirmation-design boundary, change its revision/hash rules, create a reverse dependency, or change any task/REQ/DEP/checkbox field.
- **Publication and evidence limit:** ADR-0022 and ADR-0023 were not visible in `docs/adr/` when these references were recorded. These are coordinator-ruling references, not claims that the ADR text was reviewed or that implementation/evidence is complete. Validation must be rerun after the ADR owner publishes the files.
