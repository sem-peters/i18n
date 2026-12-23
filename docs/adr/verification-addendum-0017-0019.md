# Verification Addendum for ADRs 0017–0020

- **Recorded:** 2026-12-22
- **Controlling baseline:** **ADR 0019 is the controlling handoff except for ADR 0020's narrow supersession of sustained-load distribution mechanics. ADR 0017 is non-normative background until reissued and is not implementation authority.** ADR 0009 is cited only for still-active canonical schema/versioning rules.
- **Ownership:** This addendum is in `docs/adr/**` only. No plan, API, contract, code, root, or benchmark file was edited by the ADR owner during this remediation.
- **Status:** **ADR 0020 profile publication is confirmed as reported below, but current commands fail. Earlier TODO results are historical, not clean passes. Profile confirmation does not clear previously reported parse/schema failures. No production implementation, phase gate, or requirement completion is claimed.**

## 1. Active baseline and explicit HELD material

### Active, independent of ADR 0017

- **ADR 0019 controls** strong exact-byte ETag algorithm v1, with ADR 0009 cited only for still-active canonical schema/versioning rules. Actual bytes determine `representationSha256`; environment reorder MAY change ETag and returns **200 with the new coherent body** for the old validator. **304 is allowed only with the current validator.** Projected ETag v2 and withdrawn fixtures are not evidence.
- No-maximum retention, canonical `resultExpired`, recovery state machines in ADR 0019, stack adoption-pending wording, and ADR 0015/`benchmark-profile-v1.json` authority remain active.
- P1-002 owns production logical schema/DDL/migrations as the sole schema source. P1-010 owns harness-only fixtures and complete revalidation; fixtures are never production migrations or completion evidence. P1-006 retains internal user-directory/aggregate dependencies, with public creation in P2-013.
- Catalog mappings remain catalog-owned, custom mappings remain null, and `locale_use_catalog_entry` remains required. Identity/configuration rulings in ADR 0018 remain active only where independent of ADR 0017.
- The sustained offered run uses ADR 0020's **1,000-request superblock**: `subject = globalRequestOrdinal % 10` and `subjectResidue = floor(globalRequestOrdinal / 10) % 100`, with residues 0–94 namespace reads, 95–98 metadata reads, and 99 writes. Every subject receives 95/4/1 and each superblock contains 950/40/10 overall. Binding totals are **3,600,000 requests; 3,420,000 namespace reads and 342,000 per subject; 144,000 metadata reads and 14,400 per subject; 36,000 writes and 3,600 per subject**. Write ordinals remain deterministic and non-repeating across the full coordinate space, all 20 locales are represented, and actual coordinate/per-locale coverage is published separately. Confirmed inclusive global ordinal ranges are namespace **0..3,419,999**, metadata **0..143,999**, and writes **0..35,999**; each subject independently has **3,600 writes**. Earlier undercounted figures are withdrawn and must not be published. PERF-002 mix and targets are unchanged.
- **Published profile identity:** the API owner published atomic `profileVersion` **2026-12-22** by **atomic rename**, with profile SHA-256 **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34** and first-1,000 digest **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc** (**1,000 lines / 28,430 bytes**). Independent coordinator verification matched **line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`**. This is reported evidence, not a new execution by the ADR owner.

### HELD — not implementation inputs

- ADR 0017 section 6, generic `prepareDeletion`/`applyDeletion` replacement routes, resource-incarnation target-hash bindings, capability transitions, and any `exportIncarnationHash` are **HELD** pending a complete revision-domain key table and plan phase/DEP placement.
- No generic deletion replacement route is approved. Existing resource routes remain in the ADR 0010 registry, and the **P2-007 environment-local `deleteTranslation` is preserved**. Boolean `confirm=true` is not endorsed; any confirmation change requires separate approval.
- Revision-domain rows and tombstones are excluded from cascades and all compaction. No incarnation/ABA-prevention claim is active.
- Projected ETag v2 and withdrawn fixtures are not evidence. No undeclared confirmation-replay marker is added to v1; replay uses `summary.secretRedacted`.

## 2. ADR files edited

Updated `0002`, `0003`, `0004`, `0007`, `0008`, `0009`, `0010`, `0011`, `0012`, `0013`, `0015`, `0016`, `0017`, `0018`, `0019`, `0020`, `README.md`, and this addendum.

Key corrections include:

- ADR 0020's published atomic `profileVersion` **2026-12-22** is recorded with profile SHA-256 **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34**, first-1,000 digest **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc** (1,000 lines / 28,430 bytes), atomic-rename publication, and independent coordinator verification matching line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`.
- ADR 0017 is explicitly marked non-normative background, with section 6 and generic deletion routes marked HELD.
- ADR 0019 is declared controlling and independently restates active DDL, aggregate, catalog, ETag, retention, recovery, stack, and benchmark rules.
- ADR 0010 restores existing resource deletion routes, preserves P2-007 `deleteTranslation`, excludes held generic replacements from the approved registry, and marks deletion/incarnation error codes as HELD reserves.
- Active citations to ADR 0017 in ADRs 0007–0011, 0015, 0016, README, and this addendum were removed or clearly labeled historical/HELD.
- Task IDs remain in `Tasks/Evidence`; broad headers use related non-exhaustive requirement lists.

## 3. Exact current command results

The results below are the latest executed checks before the ADR 0020 publication confirmation. No new contract or Spectral run was performed for this addendum update; profile confirmation does not clear these failures.

### Contract suite

Command:

```bash
docs/contract/tests/run.sh
```

Latest result: **exit code 1**.

- **12 top-level subtests** and **1,047 planned leaf tests**.
- OpenAPI structural lint fails fatally with `garbage after JSON object` at character offset **210202**.
- Independent `jq` parsing reports **unmatched `}` at line 5971, column 1**.
- The other 11 top-level subtests complete; the final summary reports **1 failed of 12**. This is not a TODO pass and not a clean result.

### Spectral

Command:

```bash
cd api/openapi/v1
npx --cache /tmp/opencode/npm-cache --yes @stoplight/spectral-cli@6.17.1 lint --format json --ruleset spectral.yaml openapi.json
```

Latest result: **exit code 1 with 54 findings**:

| Code | Count |
|---|---:|
| `invalid-ref` | 51 |
| `oas3-schema` | 2 |
| `parser` | 1 |

The current OpenAPI document is unparseable, so a current operation delta is **not computable**. The approved ADR 0010 registry contains **53 operations** after restoring existing resource deletes and excluding held generic replacements. Earlier four/four deltas and TODO exits are historical and are not presented as current evidence.

### Consistency scans

- No active citation uses ADR 0017 as implementation authority; remaining mentions are explicitly non-normative, historical, or HELD.
- No undeclared confirmation-replay marker or select-one-generator wording remains.
- No task-shaped ID appears in a `Requirements:` header.
- Exact-byte ETag v1, no-maximum retention, `resultExpired`, recovery states, stack adoption-pending, and ADR 0015 profile authority are consistent across ADR 0009/0015/0019/README and this addendum.

## 4. Remaining blockers and owners

1. **API-contract owner:** repair the current OpenAPI parse failure and all 54 Spectral findings, then recompute the operation delta and rerun both commands. Generic deletion replacements remain unapproved.
2. **P1-002 / storage owner:** supply the complete revision-domain key table and atomic allocator before any incarnation/ABA rule is reissued. **P1-010 / fixture owner:** completely revalidate harness fixtures against production DDL.
3. **Benchmark owner:** make generator, tests, catalog, and fingerprints conform to normative ADR 0015/profile, including `en-GB`/`zh`. A different dataset requires an explicit superseding ADR and compatibility amendment. Publish actual coverage for the 36,000-write sequence, not full-coordinate coverage.
4. **API-contract owner:** regenerate exact-byte ETag fixtures from actual bodies. Reorder tests must produce a different ETag and 200/new coherent body for the old validator and 304 only with the current validator. Any `exportIncarnationHash` remains HELD pending revision-domain and phase/DEP approval.
5. **Root stack owners:** add real YAML/Argon2id/OIDC/JWT imports in their Phase 1 consumers and age in the encryption consumer, then tidy. Selected versions are not currently adopted. Implement canonical environment aliases and reserved namespaces before strict loading.
6. **P2-001 logout owner:** keep logout absent in Phase 1 and implement ADR 0018's narrow post-`self_logout` non-secret replay tests. Other revocation reasons do not replay.
7. **API-contract owner:** remove all retention `*MaxSeconds` fields and maximum-rejection fixtures while preserving defaults, minimums, `idempotency >= job`, and exact expiry boundaries.
8. **Plan-traceability owner:** add exactly **API-002, DFF-004, TR-007, OPS-005** to P0-003's REQ list and approve any future deletion phase/DEP placement explicitly. The governing plan was not edited here.
9. **Acceptance owners:** supply production codec, dual-database, security, backup/restore, performance, and recovery evidence. None is claimed here.

## 5. Stack evidence wording retained

> **YAML v3.0.6, `x/crypto` v0.62.0, and age v1.4.0 are selected/approved for named consumers, adoption pending and not currently present in `go.mod`. Phase 1 consumers must add real imports and tidy. PostgreSQL 16.10 is a verified local reference image/tools only, not backup/restore or clean-node certification.**

Earlier direct-pin verification and the coordinator-level license pass are historical evidence only. They do not prove current adoption after the tidy-clean revert. OIDC `v3.22.0` and JWT `v5.4.0` are also selected, adoption pending.

## 6. ADR 0020 arithmetic verification

A direct Perl check of the first 1,000-request superblock confirmed **95 namespace reads, 4 metadata reads, and 1 write for every subject**, plus **950 namespace reads, 40 metadata reads, and 10 writes overall**. The same check confirmed that the previous 100-request block assigns its only write to subject 9, demonstrating the per-subject skew that ADR 0020 removes.

The coordinator subsequently confirmed the corrected binding totals: **3,420,000 namespace reads and 342,000 per subject; 144,000 metadata reads and 14,400 per subject; 36,000 writes and 3,600 per subject**, totaling **3,600,000 requests and 360,000 requests per subject**. Confirmed inclusive global ordinal ranges are namespace **0..3,419,999**, metadata **0..143,999**, and writes **0..35,999**. Each subject independently has **3,600 writes**. Earlier undercounted figures are withdrawn and have been removed from the ADR text.

The API owner subsequently published atomic `profileVersion` **2026-12-22** by **atomic rename**, with profile SHA-256 **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34** and first-1,000 digest **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc** (**1,000 lines / 28,430 bytes**). Independent coordinator verification matched **line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`**.

This addendum records that publication and independent verification only. No machine profile, API, runner, adapter, or dataset file was edited by the ADR owner, and no new runner or acceptance suite was executed for this update. The parse/schema failures in section 3 are **not cleared** by profile confirmation and require independent rechecking; they are not clean passes.
