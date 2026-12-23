# ADR 0038: P2-013 application creation endpoints

- **Status:** Decided (P2-013 implementing agent, 2026-12-22).
- **Date:** 2026-12-22
- **Requirements:** DOM-003, AUTH-004, AUTH-010, OPS-004, API-001, API-008. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P2-013. Depends on P2-001 (auth engine + idempotency), P2-002 (roles + grants), P2-009 (canonical translation endpoints), P1-005 (audit appender), P1-006 (application/membership/grant primitives), P1-007 (languages), P1-008 (namespaces), P1-009 (environments) — all complete.

## Context

P2-013 exposes the authorized application-creation endpoint: the top-level resource in the hierarchy (application → environment → namespace → key → translation). DOM-003 requires that only an instance administrator may create an application, that creation demands a unique slug, display name, at least one language, a default source locale, and an existing initial Owner (defaulting to the creator) who receives full application-level grants, and that zero namespaces/environments are created unless explicitly supplied. AUTH-010 and RD-002 establish that creation is instance-scoped — an application-scoped grant cannot authorize a resource that does not yet exist. API-008 requires ULID single-flight idempotency with non-secret replay, payload-mismatch 409, and expiry 410. The full aggregate (application row + revision metadata + languages + namespaces + environments + initial-Owner membership/grants) must commit in ONE transaction.

## Decisions

### 1. Two new packages mirror the P2-009 layering

- **`internal/applications`** — the application-creation service (like `internal/translations` for P2-007). Owns the full aggregate orchestration, the instance-scoped authorization decision, the API-008 envelope construction, and the audit contract port. Imports no HTTP package and no concrete driver.
- **`internal/api/applicationapi`** — the HTTP wire surface (like `internal/api/translationapi` for P2-009). Owns canonical request decoding (closed ApplicationCreate body), the four-case API-008 rendering, structured error envelopes, and the `AuthorizeInstance` gate call. Imports no concrete driver (tests/architecture enforces the internal/api layering rule).

### 2. Instance-scoped API-008 idempotency

The application does not exist yet at creation time, so no application-scoped uniqueness is possible. The ADR-0011 envelope uses `ApplicationScope: "instance"` — the same scope segment the identity logout flow uses (the idempotency package's scope pattern `^(instance|application:<slug>)$` explicitly supports it). The uniqueness scope is therefore subject + operation + instance, and the canonical payload hash covers the full creation body (slug, displayName, sourceLocale, languages, namespaces, environments, ownerUserId).

### 3. Full aggregate orchestration inside the DoTx handler

One `idempotency.Service.DoTx` transaction performs, in order:

0. **Initial-Owner existence check** (via the tx-aware `UserByIDTx` port reading through the ambient transaction — P2-013 round-1 PERF MAJOR-1) — BEFORE any content write, so a missing user records an honest 404 known-failure outcome (the no-content-write invariant, ADR-0011 §4).
1. **Slug-existence pre-check** (`ApplicationStore.BySlug` inside the ambient transaction) — BEFORE any content write, so the common duplicate-slug case records an honest 409 known-failure outcome.
2. **Application row + revision metadata** (`ApplicationStore.Create`).
3. **Languages** (`LanguageStore.Add` for each; the first becomes the default source automatically per P1-007; `SetDefaultSource` when the requested source is a later language).
4. **Namespaces** (`NamespaceStore.Add` for each).
5. **Environments** (`EnvironmentStore.Create` for each; creation never copies values).
6. **Initial-Owner designation** (`MembershipStore.DesignateInitialOwnerVerified` — membership + full `FullApplicationGrantScopes` set as one multi-row INSERT, skipping the redundant requireApplication/requireUser reads — P2-013 round-1 PERF MAJOR-2b).
7. **Derived structure revision** — computed as `InitialStructureRevision + len(languages) + len(namespaces) + len(environments) + (SetDefaultSource called ? 1 : 0)` instead of a `Revisions` SELECT (P2-013 round-1 PERF MAJOR-2b). Verified against the stored revision by `TestDerivedStructureRevisionMatchesStored` on both backends.

### 4. The PostgreSQL unique-violation poisoning constraint (load-bearing)

`ApplicationStore.Create` (the P1-006 primitive) uses a plain `INSERT` with `isUniqueViolation` classification — it predates the ADR-0031 §5 `ON CONFLICT DO NOTHING` pattern that the role/membership/grant stores adopted. Inside an ambient DoTx transaction on PostgreSQL, a raised unique violation aborts the entire transaction (SQLSTATE 25P02), which would poison the completed-idempotency-record write and surface as 503 `idempotency_recovery_required` instead of the intended recorded 409.

The decision: **pre-check slug existence inside the DoTx handler** (step 1 above) so the common duplicate case never reaches the INSERT. A concurrent insert racing between the pre-check and the INSERT still fires the unique constraint; that race is returned as a **non-nil error** (roll back + idempotency recovery) on BOTH backends for consistent behavior, never as a recorded outcome — the transaction may be poisoned on PostgreSQL, so recording is not honest there. This mirrors the no-content-write invariant `internal/translations` documents for its own mutate functions.

### 5. Authorization: AuthorizeInstance gate + service re-authorization

The handler calls `enforcer.AuthorizeInstance(w, r, authz.ActionCreateApplication)` after grant-independent request validation. The service re-authorizes through `engine.Authorize` with `Instance: true` as defense in depth (the same pattern P2-009 established). Denial is 403 `permission_denied` in every policy mode — instance routes are not single-resource lookups, so the anti-enumeration 404 shape does not apply. Application access administrators (`access.manage` holders) hold no instance powers and are denied; API-key subjects never hold instance powers (AUTH-010).

### 6. Grant-independent validation ordering

The handler validates the complete request shape (closed body schema, slug/locale/display-name grammar, duplicate detection, source-locale membership) BEFORE the authorization gate, so a caller without the instance-administrator marker receives the identical 400 as an authorized caller for every malformed input (ADR-0030 round-1 F1). The service re-validates identically as defense in depth for non-HTTP callers. Catalog resolution (`language_not_in_catalog`, `locale_use_catalog_entry`) is validated by the service before the idempotency flow.

### 7. Four-case API-008 rendering (same model as ADR-0036 §5)

| Case | Response | Idempotency-* headers |
|---|---|---|
| Pre-record rejection (validation, authorization, fresh idempotency 400/409/410/503) | error-v1 envelope, mapped status | **none** |
| Recorded first-execution success | 201 `mutation-result-v1` | `Idempotency-Replayed: false` + payload-hash + expires-at |
| Recorded first-execution failure (409 duplicate slug, 404 unknown owner) | error-v1 envelope at the recorded status with the mapped registry code | `Idempotency-Replayed: false` + payload-hash + expires-at |
| Replay | `idempotent-replay-v1` at the original status with `failure{code,retryable}` iff originalStatus >= 400 | `Idempotency-Replayed: true` + payload-hash + expires-at |

### 8. Summary shape: no changeCounts, no revisionVector

The recorded summary uses the closed field set {resourceType, resourceId, state}. The common-v1 `changeCounts` field names (createdKeys, modifiedValues, ...) are translation-grid-centric and do not describe application structure creation truthfully, so the object is omitted rather than emitting counts that could be false (the same rule ADR-0036 §6 records for operations without a truthful count signal). `revisionVector` is omitted for the same reason P2-009 recorded: the closed schema requires a full contentRevision/structureRevision/exportStructureHash triple, and fabrication would put false data on the wire. `resourceId` is bounded to the published maxLength:128 via `boundResourceID` (the ADR-0006 slug grammar bounds slugs to ≤32 bytes, so the readable form always fits; the compact hash form is retained as the single emission choke point).

### 9. Audit contract port with durable ApplicationBridge

Two audit actions are defined and emitted through the `AuditRecorder` port after a committed first execution (replays never re-emit):

- `application.created` — with changeCounts {languages, namespaces, environments} and the resulting structure revision.
- `application.initial-owner.designated` — with the owner's stable user ID and changeCounts {grants: 9} (the full application grant set size).

The durable `AuditAppender` bridge **is wired** by the audit package as `ApplicationBridge` (`internal/audit/applications.go`, added in P2-013 round-1 SPEC M1 fix), mirroring the `IdentityBridge`/`AccessBridge` pattern: the one-directional dependency `audit → applications` means this package never imports `internal/audit`. The conformance fixture wires a composite recorder (recording fake + durable bridge) so both the contract-point `audit_evidence` case and the durable-append cases (`durable_audit_append`, `durable_audit_replay_emits_no_second_event`, `durable_audit_recorded_failure_emits_no_event`) run against the same stack. The original round-1 submission falsely claimed the bridge "is wired" when only the contract port existed; this was corrected in the round-1 fix. Note: "is wired" refers to the conformance fixture wiring — the production composition root wiring is P2-014 scope.

### 10. Request body shape (OpenAPI ApplicationCreate schema)

The closed body carries: `applicationSlug`, `displayName`, `sourceLocale`, `languages[]` (each {locale, custom}; `displayName`/`catalogVersion` accepted but ignored — display names resolve from the catalog and the mapping is catalog-owned per ADR-0008), `initialOwnerUserId` (optional; default creator), `namespaces[]` (each {namespaceSlug, displayName}), `environments[]` (each {environmentSlug, displayName}; `position` accepted but ignored — initial environments append in request order per DOM-006). Unknown fields are rejected (additionalProperties: false). The Google Translate mapping is never client-supplied.

## Round-1 Review Dispositions (2026-12-22)

### SPEC M1 — Creation auditing not durable (MAJOR, blocking) — FIXED

**Finding:** `internal/applications/audit.go` defined only the contract port; `NewService` silently defaulted to `NoopAuditRecorder`. No `ApplicationBridge` existed in `internal/audit/`. ADR decision 9 falsely claimed the bridge "is wired."

**Fix:** Added `ApplicationBridge` (`internal/audit/applications.go`) mirroring the `IdentityBridge`/`AccessBridge` sync pattern. Wired in the conformance fixture as a composite recorder (recording fake + durable bridge). Added three durable-append conformance cases: `durable_audit_append`, `durable_audit_replay_emits_no_second_event`, `durable_audit_recorded_failure_emits_no_event` (renamed in round-2 from `durable_audit_rollback_emits_no_event`). Corrected ADR decision 9.

### PERF MAJOR-1 — Connection-pool deadlock (MAJOR, blocking) — FIXED

**Finding:** The step-0 user-existence check and `DesignateInitialOwner`'s internal `requireUser` read through the pool-backed `ExistingUserLookup` port, acquiring a second pool connection inside the `DoTx` transaction. Deadlock at `MaxOpenConns(1)`; SQLite `:memory:` forces pool=1, guaranteeing deadlock.

**Fix:** Added `identity.UserStore.ByIDTx(ctx, db, id)` — a tx-aware variant that reads through the given `DBTX` handle. Changed `Config.Users` to `Config.UserByIDTx func(ctx, db, id)`. The service's `storesOver(tx)` wraps this into the `ExistingUserLookup` port for all tx-bound stores, so `DesignateInitialOwner`'s internal `requireUser` also reads through the ambient transaction. Added `pool_exhaustion_no_deadlock` conformance case (MaxOpenConns(1), proves no deadlock on both backends).

### PERF MAJOR-2 — Redundant round-trips + no item caps (MAJOR, blocking) — FIXED

**Finding (a) — no item caps:** OpenAPI `ApplicationCreate` had no `maxItems` on languages/namespaces/environments; only bound was 1 MiB body. A ~19k-namespace body meant ~57k round-trips in one held transaction.

**Fix (a):** Added `MaxCreateLanguages=64`, `MaxCreateNamespaces=256`, `MaxCreateEnvironments=256` constants in the service; enforced in `validateCommand` and handler `validateCreateBody`. Mirrored as `maxItems` in the OpenAPI schema. Added `item_caps_enforced` conformance case.

**Finding (b) — redundant RTs:** 9 individual grant INSERTs, `requireApplication`/`requireUser` reads redundant with same-tx verifications, final `Revisions` SELECT derivable.

**Fix (b):** 
- `GrantStore.insertAllTx` — chunked multi-row INSERT collapsing 9 grant INSERTs into 1 round-trip. Used by both `DesignateInitialOwner` and `DesignateInitialOwnerVerified`.
- `MembershipStore.DesignateInitialOwnerVerified` — creation-context variant skipping `requireApplication`/`requireUser` (both already verified inside the same ambient transaction). FK constraints remain the integrity backstop. Added to the `TestNoAggregateOrchestration` allowlist as a deliberate addition.
- Derived final structure revision (no SELECT): `InitialStructureRevision + L + N + E + (SetDefaultSource ? 1 : 0)`. Verified by `TestDerivedStructureRevisionMatchesStored` on both backends across 4 creation shapes.

**RT measurement (analytical, 2/2/2 aggregate, source = first language):**

| Step | Before | After |
|------|--------|-------|
| 0. User check (tx-aware) | 1 | 1 |
| 1. Slug pre-check + app Create | 3 | 3 |
| 2. Languages (2×4: lock+count+INSERT+advance) | 8 | 8 |
| 3. Namespaces (2×3: lock+INSERT+advance) | 6 | 6 |
| 4. Environments (2×4: lock+count+INSERT+advance) | 8 | 8 |
| 5. Owner designation | 12 (requireApp+requireUser+membership+9 grants) | 2 (membership+bulk grants) |
| 6. Final revision | 1 (SELECT) | 0 (derived) |
| **Total** | **39** | **28** |

**Savings: 11 RTs (28% reduction).** With source ≠ first language (SetDefaultSource called), before=43, after=32.

**Finding (c) — per-item lock/count overhead:** Each `Add`/`Create` takes a revision-row lock and reads COUNT/MAX position — redundant in the creation context.

**Disposition (c):** Documented, not eliminated. The lock/count reads are load-bearing for the general-purpose mutation endpoints (P2-009/P2-011/P2-012) where concurrent modification is possible. Creating creation-specific variants that skip them was deferred: the item caps bound the worst-case overhead, and creation is not the latency-sensitive path (runs once per application, not per translation write). Rationale documented at the call site in `service.go`.

### Spec minor m1 — atomic_full_aggregate_rollback cannot demonstrate rollback — FIXED

**Finding:** The unknown-owner 404 fires at step 0 BEFORE any content write, so the existing `atomic_full_aggregate_rollback` case cannot prove rollback of written content.

**Fix:** Added `mid_aggregate_rollback` conformance case. Drops `application_grants` (no FK dependents on either backend) so the first grant INSERT inside `DesignateInitialOwnerVerified` fails AFTER the application, language, namespace, environment, and membership writes. Asserts zero residual rows in all queryable tables plus zero durable audit events.

### Spec minor m2 — catalog-resolution path has no e2e coverage — FIXED

**Fix:** Added `catalog_resolution` conformance case with three sub-cases: (a) custom language creation succeeds (uses "x-acme" with custom:true — a valid BCP-47 private-use tag), (b) `language_not_in_catalog` 400 (uses "zh" with custom:false — valid BCP-47 but not in catalog), (c) `locale_use_catalog_entry` 400 (uses "en" with custom:true — a catalog entry incorrectly marked as custom).

### Quality minors M1-M6 — ALL FIXED

- **M1:** `InitialOwnerUserID` zeroed on replay/failure (was populated unconditionally). Domain fields now populated only on committed first-execution success.
- **M2:** Summary states use service-level codes (`CodeApplicationConflict`, `CodeUserNotFound`) instead of ad-hoc strings, matching the P2-009 state=code convention.
- **M3:** Unit-test fixture maps only `identity.ErrUserNotFound` to `domain.ErrUserNotFound`; infrastructure errors propagate.
- **M4:** Handler comment corrected — documents that catalog resolution exists only in the service and runs before `authorizeInstance`, making catalog errors grant-dependent on the HTTP path (residual, accepted).
- **M5:** `boundResourceID` negative-slice guard added (prefix > 128 bytes no longer panics).
- **M6:** `requireNoQueryParams` malformed-pair bypass (`?a=b;c=d`) — pre-existing in translationapi too; flagged for shared-helper fix, no action in P2-013.

## Round-2 Review Dispositions (2026-12-23)

### CONFIRMED MAJOR — Audit-append path pool deadlock under MaxOpenConns(1) — FIXED

**Finding (4 independent reviewers):** `Appender.Append` opens a tx via `contract.WithTx` → `BeginTx` holds the sole pool connection. Inside the tx, `AppendTx` calls `a.keyMaterial(ctx, keyID)`; on cache miss this calls `keySource.KeyMaterial` → `secrets.Store.Load` reads through the POOL (not the tx). At `MaxOpenConns(1)` the load needs a 2nd connection while the tx holds the only one → blocks until the 5s `recordAuditTimeout` → event dropped. Both per-creation appends fail: 2×5s ≈ 10s, 0 durable events. The `pool_exhaustion_no_deadlock` case PASSED because it only asserted Status==201 — the deadlock was masked. Affects all bridges sharing the Appender (IdentityBridge, TranslationBridge, ApplicationBridge).

**Fix (option a — hoist key-material load out of the append tx):** Added `Appender.preloadActiveKeyMaterial(ctx)` — reads the active keyID and warms the key-material cache BEFORE `BeginTx`. Called at the start of `Appender.Append`. The preload is best-effort (errors ignored; `AppendTx` surfaces them authoritatively inside the tx). By the time `AppendTx` runs, the cache is warm and `keyMaterial` returns without a pool read — the circular wait is eliminated. A key rotation racing between the preload read and the tx's FOR UPDATE key read would cause a cache miss inside the tx; this cannot occur while only the genesis key exists (rotation is P7-003, not yet implemented). Direct `AppendTx` callers (bootstrap/recovery flows) are documented with the same constraint.

**Test updates:** `TestAppenderDoesNotCacheFailures` and `TestAppenderDoesNotCacheEmptyMaterial` updated — the preload consumes one key-source call per Append on cache miss, so the failure-injection sources now fail on the first TWO calls (preload + AppendTx of the first Append). Cache semantics (failures not cached, successes memoized) are unchanged.

**Regression assertions added:** `pool_exhaustion_no_deadlock` now asserts `appendErrors.count() == 0` AND `durableAuditCount == 2` — previously masked the bug by only asserting Status==201. Suite time dropped from ~22s to ~1.5s (the 10s deadlock timeout is gone).

### Round-2 Minors — ALL FIXED

- **Quality M1 / UX #4 (M5 guard panic):** The round-1 `boundResourceID` guard sliced `hexFull[:maxSummaryResourceIDBytes]` (128) against a 64-char sha256 hex — itself a panic. Fixed to return the bare `hexFull` (64 chars, always within the 128-byte limit). Added `TestBoundResourceIDGuardBranch`.
- **Quality M2 (insertAllTx ON CONFLICT):** `insertAllTx` used plain multi-row INSERT + `isUniqueViolation`; a unique violation inside an ambient PG tx aborts it (SQLSTATE 25P02). Fixed to use multi-row `INSERT ... ON CONFLICT DO NOTHING` + RowsAffected check, matching the `insertTx` discipline. Conflict detection: `affected != len(chunk)` → `ErrDuplicateGrant`.
- **Quality M3 (stale comments):** (a) Suite header no longer claims "NO durable audit appender wiring"; (b) `mid_aggregate_rollback` doc corrected (drops `application_grants`, not `environments`); (c) `durable_audit_rollback_emits_no_event` renamed to `durable_audit_recorded_failure_emits_no_event` (it tests the recorded-404 path, not true rollback — true rollback is covered by `mid_aggregate_rollback`); (d) ADR catalog sub-case corrected (`locale_use_catalog_entry` uses "en"+custom:true, not "x-acme"); (e) ADR decision 9 clarified (fixture wiring, not production).
- **Quality M4 / Coherence #7 (NoopAuditRecorder silent default):** `NewService` now returns an error on nil `Audit` — fail-fast for OPS-004 control, mirroring the `UserByIDTx` pattern. Tests that genuinely need no audit pass `NoopAuditRecorder` explicitly.
- **Quality M5 / Coherence #10 (circular revision verification):** `durable_audit_append` now asserts the emitted event's `structure_revision` equals the stored `appStore.Revisions(...)` value — breaking the derivation formula would now fail this case.
- **Quality M6 / TESTS #1 (caps/RT claims partially guarded):** `item_caps_enforced` now has three sub-cases (languages, namespaces, environments) using valid values (BCP-47 private-use locales, ADR-0006 slugs) that would pass downstream validation — proving the cap itself is the rejection reason.
- **UX #2 (item-cap validation messages):** Accepted as residual — the service emits helpful messages but the wire renders the generic `validation_failed` envelope. Populating `details[{field,reason,message}]` grant-independently is a shared-helper concern beyond P2-013 scope.
- **UX #3 (OpenAPI ignored-field descriptions):** `LanguageInput.catalogVersion` description corrected (accepted but ignored; no `catalog_version_conflict` check exists). `EnvironmentInput.position` description corrected (accepted but ignored; creation appends in request order). `EnvironmentInput` schema description updated.
- **Coherence #6 / TESTS #3 (InitialOwnerUserID zero-on-replay unasserted):** Added assertion in the idempotent replay test — `second.InitialOwnerUserID == ""` on replay.
- **Coherence #8 (bridge asymmetry):** `ApplicationBridge` uses sync `func(error)` + inline append vs `TranslationBridge`'s async `func(AuditFailure)` + background queue. Documented as accepted: the creation path emits exactly 2 events per application (not per-translation-write volume), so the sync inline append is acceptable; the async pattern is justified for the translation path's higher event volume. The `TranslationBridge` was externally modified during the round-1 session (async rewrite); the `ApplicationBridge` intentionally mirrors the `IdentityBridge`/`AccessBridge` sync pattern.
- **Coherence #3 (ADR case-name drift):** ADR updated with correct case names.

## Round-3 Review Dispositions (2026-12-23)

### MAJOR — Direct AppendTx paths deadlock at MaxOpenConns(1) with cold key cache — FIXED

**Finding (quality reviewer, empirically proven):** The round-2 `preloadActiveKeyMaterial` fix covers only `Appender.Append`. Direct `AppendTx` callers still hit the circular wait at `MaxOpenConns(1)` with a cold key cache:
- `IdentityBridge.AppendAuditTx` (bootstrap/recovery, called inside caller tx)
- `AccessBridge.AppendAccessAuditTx` (REQUEST-PATH delegation mutations inside idempotency DoTx tx)

The composition root did NOT warm the cache at startup, so the cache is cold at every process start. At the supported `database.maxOpenConns:1` config, first-boot bootstrap cannot complete (deterministic availability break). Empirical proof: AppendTx inside caller tx at pool=1, cold cache → context deadline exceeded after 4s, 0 durable events; same call with warm cache → success, 1ms.

**Fix (Option A — export WarmKeyCache + wire at startup):**
1. Added exported `Appender.WarmKeyCache(ctx) error` — loads the active key's HMAC material into the cache outside any transaction. Returns errors (unlike the best-effort internal `preloadActiveKeyMaterial`) so the caller knows if warmup failed.
2. Wired in the composition root (`cmd/server/identity.go`) after `EnsureActiveKey` + key material provisioning. Warns on failure (does not fail startup — the cache self-heals on the first successful `Append`).
3. Wired in all conformance fixtures (`p2_013_fixture.go`, `mutation_audit_suite.go`, `bootstrap_audit_append_suite.go`, `p2_003_fixture.go`, `p2_004_fixture.go`).
4. Added regression test `TestAppendTxWarmCacheNoDeadlock` — at `MaxOpenConns(1)`, after `WarmKeyCache`, direct `AppendTx` inside a caller-opened tx succeeds on both backends. Uses a `poolReadingKeySource` that reads through the pool (simulating `secrets.Store.Load`) to prove the deadlock condition is real.
5. Updated the `AppendTx` doc comment — corrected the wrong claim that direct callers "run during startup when the pool is not exhausted" (AccessBridge is request-path); now references the exported `WarmKeyCache`.

**Why not Option B (tx-aware key source):** Option A is simpler, requires no interface change to `KeyMaterialSource`, and matches the existing `Append` preload pattern. Option B would require a `KeyMaterialTx(ctx, db, keyID)` variant on the interface and tx-bound reads in the secrets store — a larger change reserved for if Option A proves insufficient.

### Round-3 Minors — ALL FIXED

- **AppendTx doc advises unexported methods:** Fixed — now references the exported `WarmKeyCache` instead of `preloadActiveKeyMaterial`/`keyMaterial`.
- **Active-key SELECT duplicated 4x:** Extracted to shared `activeKeyQuery` const in `appender.go`.
- **Stale NoopAuditRecorder comment** (`internal/applications/audit.go:81-82`): Fixed — no longer claims "is the default"; documents the R2 M4 fail-fast behavior.

## Consequences

- The application-creation endpoint is published with a conformance suite (`application_creation`, **25 cases**) running on both backends, registered in `conformance.SuiteManifest` so the same cases serve `make conformance SUITE=application_creation` and `make security SUITE=application_creation`, plus wrapper scripts (`scripts/conformance/application_creation.sh`, `scripts/security/application_creation.sh`).
- Package unit tests cover the service (validation, summary rendering, boundResourceID, full end-to-end on both backends including replay, payload-mismatch, duplicate-slug, unknown-owner, designated-owner, full-aggregate, non-admin denial, access-admin escalation denial, API-key denial, expiry, derived-revision verification) and the handler (body decoding, grant-independent validation, four-case rendering, error mapping order, mounted routes behind the real Authenticator).
- P2-014's composition root mounts `applicationapi.NewHandler(service, enforcer).Routes()` behind `Authenticator.Middleware` (plus `RequireCSRF` for cookie mutations), enables `authz.WithCache()` with invalidation wiring per ADR-0035 §6, and wires the durable `ApplicationBridge` from `internal/audit` into the applications service's `AuditRecorder` port.
- The PostgreSQL unique-violation poisoning constraint (decision 4) is documented at the pre-check site; if `ApplicationStore.Create` is ever migrated to the ADR-0031 §5 `ON CONFLICT DO NOTHING` pattern, the pre-check remains valid (defense in depth) but the race-case comment should be revisited.
- The OpenAPI document's `createApplication` operation (`POST /v1/applications`) is now backed by an implemented handler; the "contract skeleton only" description should be updated by P2-014 when the composition root mounts it.
