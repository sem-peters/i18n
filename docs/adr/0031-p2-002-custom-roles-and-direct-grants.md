# ADR 0031: P2-002 custom roles, direct user grants, and idempotent access mutations

- **Status:** Decided (P2-002 implementing agent); round-1 review findings F1–F4 and minors addressed; plan-owner ratification pending.
- **Date:** 2026-12-22 (round-1 review fixes same day)
- **Requirements:** AUTH-004, API-008
- **Tasks/Evidence:** P2-002. Task reference only; no requirement is marked complete. API-008 (contributions; completion remains with P9-009 traceability). AUTH-002/AUTH-003/AUTH-005 evidence is contributed where the cases exercise them.

## Context

P2-002 must deliver AUTH-004: applications may define reusable named roles containing scoped grants; users (and later API keys, P2-004) may receive roles or direct grants; Viewer/Translator/Maintainer/Owner exist as creation templates, not immutable restrictions; instance administration remains separate. Every public role/grant mutation must use the P2-001 API-008 primitive (ADR-0011/ADR-0019, ADR-0028 §6) with ULID single-flight, payload-mismatch 409, replay, and expiry 410. P1-002 migration 0003 already created `application_roles` and `application_role_assignments` as structure only; the role→grant mapping did not exist. ADR-0028 §2 requires grant issuance to reject mis-leveled scope forms, and ADR-0002 keeps `internal/domain` from importing `internal/authz`.

## Decisions

### 1. Package layout (ADR-0002 boundaries)

- **`internal/domain/roles.go`** — the `RoleStore` persistence primitive over `application_roles`, `application_role_grants` (new migration 0012), and `application_role_assignments`: role CRUD, role grant add/remove/list, user assignment/unassignment/listing, and the four creation templates. It validates only the opaque scope *shape* (`ValidateScope`); it makes no authorization decision and applies no idempotency.
- **`internal/domain/grants.go`** — the `GrantStore` direct-grant primitive, extended with `ListEffectiveScopesForUser`, the single-statement direct ∪ role-expanded union read the engine evaluates through (see §6). *(P2-002 R2, ux minor 1: an earlier §1 draft attributed this role-expanded scope read to `RoleStore` as `ListScopesForUser`; the read lives on `GrantStore` as `ListEffectiveScopesForUser`.)*
- **`internal/authz/roles.go`** — `RoleExpandedGrantReader`, the P2-002 `GrantReader` adapter the ADR-0028 §1 port anticipated: it unions direct grants with role-expanded scopes (deduplicated, sorted) so the engine evaluates role-derived scopes through the identical `ParseGrantScope`/`Covers` path. API-key subjects still read as the empty set until P2-004 (fail closed).
- **`internal/access/service.go`** — the idempotent access-mutation service. Every mutation method builds the ADR-0011 canonical payload envelope for its operation and executes through `idempotency.Service.DoTx`, so the domain write and the completed idempotency record commit in ONE transaction. It owns scope-vocabulary enforcement (below) and post-commit cache invalidation. It is not an HTTP handler; route mounting belongs to P2-014.

### 2. Migration 0012: `application_role_grants`

```sql
CREATE TABLE application_role_grants (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    role_slug TEXT NOT NULL,
    scope TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, role_slug, scope),
    FOREIGN KEY (application_id, role_slug) REFERENCES application_roles (application_id, slug) ON DELETE CASCADE
);
```

Both FKs cascade: deleting a role revokes its grants and assignments immediately and completely; deleting an application cascades to the table directly (the P1-010 deletion-fixture catalog requires every `application_*` table to carry a direct `ON DELETE CASCADE` FK to `applications` — the same dual-FK pattern migration 0003 uses for `application_role_assignments`). The committed deletion fixture document (`docs/contract/fixtures/deletion/fixture-ddl-v1.json`) was regenerated per its documented routine-maintenance procedure after this DDL change. `migrations.ExpectedTables`/`StructureTables` include the new table.

### 3. Templates are creation-time stamping, not restrictions

`RoleTemplate` (`viewer`/`translator`/`maintainer`/`owner`) maps to a fixed initial application-scope grant set derived from the AUTH-003 matrix:

| Template | Initial grants |
|---|---|
| viewer | `content.read` |
| translator | `content.read`, `content.write`, `content.auto-translate` |
| maintainer | translator + `environment.copy`, `environment.exact-replace`, `structure.manage`, `application.manage`, `audit.read` — deliberately NOT `access.manage` (the separate trusted grant, AUTH-005/AUTH-006) |
| owner | the complete `FullApplicationGrantScopes` set (DOM-003 initial Owner) |

`CreateFromTemplate` stamps the role and its grants in one transaction. Afterwards the role is ordinary mutable data: editing it never affects other roles created from the same template, and no template check exists on any later mutation. This is what "templates, not immutable restrictions" means mechanically. Template names are case-sensitive; unknown names are rejected with `ErrUnknownRoleTemplate`.

### 4. Scope-vocabulary enforcement and the single validation shape (service layer)

ADR-0028 §2: "grant issuance (P2-002) must reject mis-leveled forms." Because ADR-0002 prohibits `internal/domain` from importing `internal/authz`, the access service validates every issued scope with `domain.ValidateScope` (shape) AND `authz.ParseGrantScope` (vocabulary level rules: management capabilities only at application scope; copy/exact-replace only at environment or application scope; content capabilities at all three levels) BEFORE the idempotency flow. This matches the ADR-0011 processing order — request/schema validation precedes the scoped lookup — so a malformed scope is a 400-class rejection that creates no idempotency record and leaves the key usable for a valid payload. Domain-state outcomes (missing application/role/user, duplicates) are recorded known-failure outcomes inside the handler, so retries replay the original status per API-008.

**Round-1 F1 (validation taxonomy):** every request-shape rejection has exactly one shape, `*access.ValidationError` (unwrapping to the causing sentinel — `domain.ErrInvalidSlug`, `authz.ErrInvalidScope`, `access.ErrInvalidUserID`, … — for `errors.Is` classification). The former unexported `errValidationFailed` sentinel-wrap pattern is deleted. `buildRequest` validates the caller subject AND the application slug (every operation's path parameter) and wraps any residual envelope-construction failure in `ValidationError` instead of returning it raw (which would have surfaced as a 500). All envelope inputs are pre-validated by the calling method, so `HashEnvelope` cannot fail on caller data. A malformed target user ID reports `ErrInvalidUserID`, deliberately distinct from `domain.ErrUserNotFound` (a well-formed ID matching no user) — conflating them would misreport a malformed request as a missing resource (spec minor 2).

### 5. Insert path: shared ON CONFLICT DO NOTHING helper (backend-parity fix)

The P2-002 service tests caught a genuine ARC-003 parity hazard: on PostgreSQL a unique violation inside a `DoTx` handler aborts the whole transaction (SQLSTATE 25P02), so a duplicate detected by the insert could not be recorded as a clean 409 outcome — the `completeTx` write then failed and the record fell to `recovery_required` (503), while SQLite (which does not abort) recorded the 409 correctly. The insert paths of the stores this service composes therefore use `INSERT ... ON CONFLICT DO NOTHING` with a `RowsAffected` check, returning the same domain sentinels when 0 rows are affected. **Round-1 quality m4 / ux minor 1:** the pattern is extracted into the shared package-level helper `domain.insertOnConflictDoNothing` (domain.go), used by `GrantStore.insertTx`, `MembershipStore.insertTx` (converted from the pre-ADR-0031 raise-and-classify pattern), and all three `RoleStore` inserts (`insertRoleTx`, `insertRoleGrantTx`, `Assign`) — one mechanism, five call sites, identical sentinel contracts. *(P2-002 R2, quality minor 2: an earlier draft said "four call sites"; the correct count is five — `GrantStore.insertTx`, `MembershipStore.insertTx`, and the three `RoleStore` inserts.)* Verified empirically on both backends: identical syntax and semantics (SQLite ≥ 3.24 upsert, PostgreSQL ≥ 9.5), a suppressed conflict affects 0 rows and leaves the transaction usable. Each affected table carries exactly one unique constraint (its primary key), so a suppressed conflict is always the expected duplicate; foreign-key violations are NOT suppressed and remain the integrity backstop. All pre-existing P1-006 store tests pass unchanged against the new insert path. Consequence for later tasks: these stores are now safe to compose inside larger ambient transactions on both backends.

### 6. Cache invalidation ownership and the single-statement union read (AUTH-002)

The service invalidates the engine's decision-input cache after a committed, non-replayed success: target-subject invalidation for assignment/direct-grant mutations (`AssignRole`, `UnassignRole`, `GrantDirect`, `RevokeDirect`), whole-application invalidation for role-definition mutations that change every assignee's effective grants (`AddRoleGrant`, `RemoveRoleGrant`, `DeleteRole`). Replays and recorded failures change nothing and invalidate nothing. The conformance `immediate_revocation` case proves a revocation flips a warm-cache allow to deny on the very next evaluation.

**Round-1 quality m6 (torn union read):** the engine's grant read is `GrantStore.ListEffectiveScopesForUser`, which computes the direct-grant ∪ role-expanded union in ONE SQL statement (`SELECT … FROM application_grants … UNION SELECT … FROM application_role_assignments ⋈ application_role_grants … ORDER BY scope`). A single SELECT observes one snapshot on both backends (ARC-003), so a concurrent mutation cannot tear the union between two separate reads. UNION (not UNION ALL) deduplicates scopes reachable through both paths; ORDER BY keeps the result deterministic for the decision-input cache. The `RoleExpandedGrantReader` adapter calls this one method; the former two-statement read in the adapter is removed.

### 7. Operation set, route shapes, and envelope targets

Nine operations, named by their future OpenAPI operationIds (ADR-0010), pinned in the `operations` registry (id, method, route template, body fields) and pinned against drift by `TestOperationRegistry` (quality m7). **Round-1 F2 (route shapes):** every mutation is path-identified and no DELETE carries a request body — RFC 9110 §9.3.5 gives DELETE bodies no defined semantics, and the six existing contract DELETEs are all path-identified with `requestBody: false`. Grant scopes are path-safe (':' and '.' are valid pchar), so the four grant mutations identify the scope in the path: `addRoleGrant` PUT `/v1/applications/{applicationSlug}/roles/{roleSlug}/grants/{scope}`, `removeRoleGrant` DELETE the same, `grantDirect` PUT `/v1/applications/{applicationSlug}/users/{userId}/grants/{scope}`, `revokeDirect` DELETE the same. `buildRequest` enforces each operation's body shape at runtime (a no-body operation given a body, or an unknown body field, is a `ValidationError`). The idempotency scope is (caller subject, operation, `application:<slug>`); the canonical payload hash covers the target path parameters and the canonical-JSON body, so different logical requests never collide and identical retries hash identically. **Forward-looking scope-key assumption (P2-002 R2, spec minor 3):** the application scope key uses the application *slug*, which is stable only because slugs are immutable in v1 (DOM-002 — `ApplicationStore` exposes `UpdateDisplayName` but no slug mutation). If slugs ever became mutable or reusable, the scope key must switch to the immutable application ID to keep idempotency records correctly scoped; P2-014 (and any later task mounting these mutations) must preserve this assumption or revisit the scope key. Result summaries use only the closed non-secret field set (`resourceType`/`resourceId`/`state`) and are precomputed before the idempotency flow (quality m8 — no fallible summary construction, hence no panic, inside handlers); failure outcomes use only the closed registry codes (`resource_not_found` 404, `resource_conflict` 409, `validation_failed` 400) — no new error codes were added to `docs/contract/error-codes-v1.json`.

**Status codes (ux minor 5 decision):** POST collection creation (`createRole`) returns 201; every path-identified PUT/PATCH/DELETE mutation returns 200 with its result summary. Rationale: 201 marks resource creation via POST on a collection; the path-identified mutations are idempotent state transitions on an identified resource whose response carries the result summary, so 200 is uniform across them.

**Contract ratification (quality m7):** `api/openapi/v1/openapi.json` currently defines no role/grant paths (their publication is P2-014 scope). The registry above is the proposed contract: P2-014 must ratify these exact operationIds, methods, and route templates into the OpenAPI document, and `TestOperationRegistry` fails on any drift in the meantime.

### 8. Migration 0013: role-assignment index (round-1 F3, perf M1)

`application_role_assignments`'s primary key (application_id, user_id, role_slug) leads with (application_id, user_id), so the role-scoped access paths are unserved: `ListAssignmentsForRole` (application_id, role_slug) and the role/application-delete cascades on the composite FK (application_id, role_slug). Migration 0013 (both backends, following the 0011 convention) adds `CREATE INDEX application_role_assignments_app_role ON application_role_assignments (application_id, role_slug, user_id)` — leading with the FK child columns and continuing through the remaining PK column, so role-scoped lookups and cascades use a pure index prefix and full-identity lookups remain pure index conditions. `application_role_grants` needs no index (its PK already leads with both FK child-column sets). Verified by `TestRoleAssignmentIndex_EXPLAIN`: after seeding 5,000 assignment rows, the backend-native EXPLAIN of the role-scoped lookup references the index on both SQLite and PostgreSQL.

### 9. Deliberately out of scope

Caller authorization (the HTTP layer authorizes `access.manage` through the engine before calling the service; delegation safeguards, cross-application escalation, and last-owner protection are P2-003), HTTP route mounting (P2-014), API-key subjects (P2-004), membership orchestration (P2-003/P2-013), and durable audit emission (P2-012). Role assignment requires an existing user and an existing role in the same application, but NOT an existing membership — consistent with P1-006 direct grants, which also do not require membership; membership orchestration is separately owned.

### 10. Performance characteristics (round-1 perf minors)

- The engine's per-decision grant read is one indexed statement (`ListEffectiveScopesForUser`), halving the former two-round-trip read and eliminating the torn-union window (m6).
- Role-scoped assignment lookups and role/application-delete cascades use the migration 0013 index (F3/perf M1, EXPLAIN-verified).
- Result summaries are three small canonical maps precomputed once per mutation (not per row); store construction per handler is struct allocation only. No per-row ORM writes exist anywhere in the access path — all mutations are single set-based statements.
- The decision-input cache bounds repeated evaluation cost; invalidation is targeted (subject or application), never a flush-all on the mutation path.

## Consequences

- P2-003/P2-004 build on `internal/access` and the role-expanded reader; API-key role/grant assignment extends the same tables' subject dimension in P2-004.
- The shared `insertOnConflictDoNothing` insert mechanism is behavior-preserving (same sentinels) but security-relevant for composition: any future ambient-transaction user of these stores inherits the parity-safe duplicate handling.
- The deletion fixture document was regenerated for migration 0012; P1-010's drift detection now covers `application_role_grants`, and the cascade probe seeds role rows so the role-table cascade assertions are non-vacuous (coherence minor 2). Migration 0013 adds only an index, which the fixture extraction deliberately skips.
- The domain absence test's exported-method allowlist now pins `RoleStore` and `GrantStore.ListEffectiveScopesForUser`, so silent API-surface growth fails there.

## Verification

- `make conformance SUITE=roles` — user assignment, direct grant, template creation, role editing, immediate revocation (cached engine), cross-application isolation, scope validation, scope isolation (same ULID across two applications), concurrent single-flight replay, payload-mismatch 409, recorded-failure replay, expiry 410 — on both backends.
- Unit tests: `internal/domain` (role persistence, templates incl. `Scopes()` copy/unknown-error, grants, assignments, cascade delete, effective-scopes union), `internal/authz` (reader union/dedup, immediate revocation), `internal/access` (table-driven idempotency contract — happy/replay/mismatch/expiry — for all nine operations; UpdateRoleDisplayName; validation taxonomy; operation-registry and body-shape pinning; assignment and direct-grant flows; template powers; scope validation; recorded-failure replay; cross-application isolation; role editing) — all on both backends.
- `TestRoleAssignmentIndex_EXPLAIN` proves the migration 0013 index is used by the role-scoped lookup on both backends.
- `go build ./...`, `go test -p 1 ./...`, `go test -race` on access/domain/authz, `gofmt -l`, `go vet`, and the architecture import-graph tests pass; the pre-existing conformance suites that compose the changed stores (`application_primitives`, `authorization_matrix`, `write_idempotency`, `deletion_primitives`, `migrations`) pass on both backends.
