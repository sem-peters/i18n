# ADR 0028: P2-001 authorization engine, scoped grant vocabulary, and durable write idempotency

- **Status:** Ratified by the plan owner (round-1 review). §3 (exact-replace capability: content.read + content.write + environment.exact-replace at environment scope) is RATIFIED as the stricter fail-closed check. §7 check-order below matches the implemented code and fixture tests (round-1 F13).
- **Date:** 2026-12-23
- **Requirements:** AUTH-002, AUTH-003, AUTH-010, API-008
- **Tasks/Evidence:** P2-001. Task reference only; no requirement is marked complete. API-008 (contributions; completion remains with P9-009 traceability).

## Context

P2-001 must deliver (a) the authorization engine that interprets the grant rows P1-006 persists, (b) the shared durable API-008 write-idempotency primitive every later public mutation depends on, and (c) the deferred public `localLogout` activation with ADR-0018 section 7's narrow post-`self_logout` replay. ADR-0011 defines the idempotency contract; ADR-0018 section 7 defines the logout replay; ADR-0019 controls retention and recovery state machines; ADR-0002 controls module boundaries. P1-006 left scope-string interpretation explicitly to P2-001 ("Scopes are opaque to the persistence layer: the authorization engine (P2-001) and the role/direct-grant task (P2-002) interpret them").

## Decisions

### 1. Package layout (ADR-0002 boundaries)

- **`internal/authz`** — the authorization engine. Imports the standard library, `internal/domain` (grant/membership store adapters), `internal/identity` (instance-administrator marker adapter), and `internal/storage/contract` (driver-neutral handle). It declares consumer-owned read ports so P2-002 (roles) and P2-004 (API keys) can wire additional grant sources without changing the engine.
- **`internal/idempotency`** — the durable API-008 primitive. Imports the standard library, `internal/canonical` (CJSONv1 codec), and `internal/storage/contract`. It imports neither `internal/identity` nor `internal/authz`; subjects are opaque strings, so no cycle is possible and later tasks reuse it unchanged.
- **`internal/identity/logout.go`** — the `localLogout` HTTP handler lives in the identity package because it needs identity internals (session-ID hashing, the session store, CSRF verification, the transport policy). It imports `internal/idempotency`. The P1-003 `Handler.Routes()` mount is deliberately left unchanged so Phase-1 route-absence evidence remains valid; the logout route mounts only through the new `LogoutHandler`.

### 2. Scoped grant vocabulary (AUTH-003 interpretation)

Grant scope strings stay opaque to storage (`application_grants.scope`) and are interpreted only by `internal/authz`. The grammar extends the P1-006 application-level constants without changing them:

```text
scope       = appScope | envScope | nsScope
appScope    = capability                              ; content.read
envScope    = "env:" slug ":" capability              ; env:prod:content.read
nsScope     = "ns:" slug ":" slug ":" capability      ; ns:prod:backend:content.read
capability  = "content.read" | "content.write" | "content.auto-translate"
            | "environment.copy" | "environment.exact-replace"
            | "structure.manage" | "application.manage" | "access.manage" | "audit.read"
```

- Slugs are the ADR-0006 grammar (lowercase ASCII, no `:`), so parsing by `:` segments is unambiguous; capabilities contain no `:`.
- Coverage (inheritance): an application-scope grant covers every environment and namespace in the application; an environment-scope grant covers its whole environment including every namespace in it; a namespace-scope grant covers exactly one namespace in one environment and never satisfies a whole-environment requirement (fail-closed, AUTH-009).
- `structure.manage`, `application.manage`, `access.manage`, and `audit.read` exist only at application scope (the matrix's smallest scope is Application); environment/namespace forms of them never match and grant issuance (P2-002) must reject them.
- Read and write are independent capabilities: `content.read` never implies `content.write` and vice versa (AUTH-002).
- **Vocabulary refinement:** `domain.maxScopeBytes` rises from 64 to 128 so a namespace-scoped grant over two maximum-length (32-byte) slugs with the longest capability (`ns:` + 32 + `:` + 32 + `:` + `content.auto-translate` = 90 bytes) remains storable. P1-006 explicitly permits vocabulary refinement without changing the storage primitive; the column is unconstrained TEXT on both backends. The P1-006 boundary test is updated from 65 to 129 bytes accordingly.

### 3. Action → required-capability mapping (the AUTH-003 matrix)

The engine owns the matrix mapping; every row requires ALL listed capabilities, satisfied by the union of the subject's direct grants (AUTH-002 allow-union), unless the instance-administrator shortcut applies:

| Action | Required capabilities (all must be covered) |
|---|---|
| Create application | instance scope: instance-administrator marker only |
| Read content | `content.read` covering (env, ns) |
| Write/upsert | `content.write` covering (env, ns); read not implied |
| Auto-translate | per selected namespace: `content.read` + `content.write` + `content.auto-translate` covering (env, ns) |
| Diff | `content.read` covering the complete source and target request scope |
| Copy previous environment | `content.read`@source env + `content.read`@target env + `environment.copy`@target env |
| Exact replace | `content.read`@target env + `content.write`@target env + `environment.exact-replace`@target env (whole-environment scope; the DFF-007 receipt is a separate domain check) |
| Manage namespaces/languages | `structure.manage` at application scope |
| Manage application/environments | `application.manage` at application scope |
| Manage members/roles/API keys | `access.manage` at application scope |
| Read audit | `audit.read` at application scope, or instance scope for installation-wide audit |

The exact-replace row is read as: the row's own capability (`environment.exact-replace`, smallest scope whole environment) plus the required-behavior column's target read/write and the out-of-engine DFF-007 receipt check. This uses the complete P1-006 vocabulary and stays default-deny; a reviewer preferring read+write alone would weaken the row's own grant, which the matrix's "Smallest scope" column contradicts.

### 4. Instance-administrator boundary (AUTH-010, P1-005 marker enforcement)

- The engine reads `users.is_instance_administrator` — the marker P1-005 persists as identity data — through the `InstanceMarkerReader` port. P2-001 is the first consumer that makes an authorization decision with it.
- The marker shortcut applies only to `SubjectUser` subjects: instance administrators pass every application-scoped check (full application access for support and recovery, AUTH-010) and every instance-scoped check.
- Application grants never confer instance powers: an `access.manage` holder (application access administrator) is denied instance-scoped actions (create application, instance audit read) exactly like any other non-administrator. API-key subjects never receive the marker shortcut.
- Only instance administrators may create applications (DOM-003/RD-002); the engine's `ActionCreateApplication` decision is the enforcement primitive P2-013's endpoint will consume.

### 5. Decision caching and invalidation (AUTH-002)

- The engine evaluates decisions purely over (a) the subject's grant-scope set per application and (b) the user marker. An optional cache stores exactly those two inputs — never final decisions — keyed by (subject, application) and (user).
- Mutations that change authorization inputs (grant/revoke, membership change, role change in P2-002, marker/disable change, application deletion) MUST call `InvalidateSubject`, `InvalidateApplication`, or `InvalidateAll`; the conformance suite proves a revocation plus invalidation flips a prior allow to deny immediately. With a nil cache the engine reads through on every call (the correctness-first default).
- Authentication (session validation, disabled-user check) always precedes engine evaluation, so disabled users never reach a cached decision (ADR-0018 section 3.1: grants are evaluated from current server-side state, never stale token claims).

### 6. Durable API-008 primitive (ADR-0011, ADR-0019)

- **Migration 0009** (both backends) creates `idempotency_records` with primary key `(subject, operation, application_scope, idempotency_key)`, the ADR-0019 state CHECK (`running`, `completed`, `recovery_required`, `aborted`), the bounded non-secret summary, failure metadata, redaction markers, `job_created_at` (for TR-007), and `expires_at`. Large request payloads are never stored — only the canonical payload hash.
- **ULID keys** are strict canonical uppercase Crockford base32 (production parser in `internal/idempotency`; lowercase and lookalikes rejected, never normalized). Expiry is `ulidTimestampMs + retentionSeconds*1000` with `now >= expiry` → 410 `idempotency_key_expired`, checked BEFORE record lookup so a cleaned-up record still returns 410 and is never re-executed. Future skew over 300 s → 400 `idempotency_clock_skew`.
- **Canonical payload hash** is the ADR-0011 CJSONv1 envelope (`schemaVersion`, `kind:"idempotency-request"`, `hashAlgorithm:"cjson-v1-sha256"`, operation, applicationScope, target{method,route,path,query}, body{mediaType,...}, optional receipt), hashed with the production `internal/canonical` codec. Golden unit tests pin byte-level compatibility with `docs/contract/fixtures/idempotency/hash-*.json` (including the `localLogout` no-body vector `sha256:edbb97e4…`).
- **Processing order** follows ADR-0011 section 3 exactly: authn/authz (caller) → ULID/skew/schema validation → expiry (410) → atomic scoped lookup (409 on hash mismatch; completed replays before any stale check; running joins single-flight) → durable `running` insert as the leader election (unique-key conflict re-reads) → first-time execution → completed outcome persisted atomically with the domain mutation (`DoTx`) or in an idempotency-only transaction (`Do`).
- **Single-flight** is an in-memory waiter optimization over the authoritative durable record: same-key concurrent callers wait up to the configured 30 s default (5–120 s configurable), then receive 503 `idempotency_wait_timeout` with `Retry-After: 1`. A durable `running` record with no local in-flight owner (single-node v1: a crashed previous run) returns 503 `idempotency_recovery_required` and is never automatically re-executed.
- **Non-secret replay:** summaries are validated against the closed field set of `idempotent-replay-v1.schema.json` (resourceType, resourceId, state, changeCounts, revisionVector, secretRedacted, receiptRedacted, receiptExpiresAt, desiredPayloadHash, changeSetHash) and bounded at 4096 canonical bytes. `FirstResponse` (which may carry a one-time secret) is returned only to the executing leader and never stored; replays return only the original status, the bounded summary, and `Idempotency-Replayed: true`.
- **Retention:** default 400 days idempotency / 30 days job-result, configurable longer with NO maximum (ADR-0019), validated `idempotency >= jobResult` (equality valid) at construction. `CleanupExpired` deletes records at/after expiry; expiry still derives from the ULID timestamp, so cleanup never makes a key executable again.

### 7. Public `localLogout` activation and narrow replay (ADR-0018 section 7)

- `POST /v1/auth/logout` (operationId `localLogout`) mounts only through the new `identity.LogoutHandler`; the P1-003 `Handler.Routes()` remain logout-free (Phase-1 absence evidence is preserved and re-tested).
- **Composition-root activation:** "public activation" is completed at the `cmd/server` composition root, which no later task owns. `newIdentityStack` constructs the shared `idempotency.Service` (retentions mapped from the validated P1-001 `retention.idempotencySeconds`/`retention.jobResultSeconds`; single-flight wait and summary bound stay at defaults-v1.json) and the `LogoutHandler` (with the durable audit bridge), then mounts `LogoutHandler.Routes()` at the exact path `/v1/auth/logout` alongside `Handler.Routes()` under a combining mux. The exact-path pattern wins for every method, so wrong methods answer 405 (the registered-path convention the OIDC suite asserts) and every other `/v1/auth/*` request keeps its P1-003/P1-004 behavior. The P1-003 composition-root test's logout-absence assertion is updated to activation evidence (POST without `Idempotency-Key` → 400 from the handler, GET → 405); the handler-level Phase-1 absence assertions in the P1-003/P1-004 suites are untouched and still pass. The offline bootstrap command shares `newIdentityStack`, so it constructs the same primitive without serving it.
- First execution requires: interactive transport mode, same-origin, session cookie, `X-I18N-CSRF` valid for the session, and an instance-scope `Idempotency-Key`. The handler runs `idempotency.DoTx` whose transaction revokes the session with reason `self_logout`, inserts the `logout_replay_records` proof row (migration 0009: subject, operation, application_scope, ULID, non-secret session key ID = family ID, session-ID hash, revocation reason, original CSRF-token hash, original status, completed/expires at), and commits the completed idempotency record — all atomically. The response is the `mutation-result-v1` envelope with `Idempotency-Replayed: false`; the browser cookie is cleared.
- **Narrow replay** (the session is revoked, so normal authentication cannot precede replay): the handler resolves the presented sid's hash to the session row, then `EvaluateLogoutReplay` enforces, in order: expiry from the ULID timestamp (410, precedence per ADR-0011 — checked before every lookup) → session-level eligibility: the session row is currently revoked with reason exactly `self_logout` else 403 `permission_denied` (administrative disable, security revocation, rotation-family reuse, and every other reason are ineligible; a session not revoked at all has no post-revocation replay to prove) → completed record lookup (absent → 401 `authentication_failed`) → payload-hash mismatch (409 `idempotency_payload_mismatch`) → record state is `completed` else 403 (running/recovery_required/aborted have no replayable logout outcome) → proof row present with `revocationReason == self_logout` else 403 → same revoked sid hash (constant-time) else 409 `resource_conflict` → same original CSRF-token hash (constant-time) else 409 `resource_conflict` → allow. Success returns the original status with `Idempotency-Replayed: true` and only the closed non-secret summary (`resourceType:"session"`, non-secret session key ID, `state:"revoked"`, `secretRedacted:true`). No replay path returns a session token, CSRF token, recovery link, or new cookie, and none authorizes any other endpoint. The session row is never resurrected. (Round-1 F13: this order matches the implemented code and the fixture tests; the pre-review ADR text had the session-eligibility check documented at the end instead of before the record lookup.)
- **Deterministic missing-CSRF error code** (round-2 MINOR-2): a request with no `X-I18N-CSRF` header answers 403 `permission_denied` ("a CSRF token is required") on EVERY path — first-execution, join-flight, and replay — regardless of race timing. The 409 `resource_conflict` CSRF-hash mismatch applies only when a token IS presented but does not match the original. This matches the first-execution path's distinction between "token required" (403) and "token invalid" (403 via ValidateCSRFToken), and ensures the error code does not depend on which concurrent request wins the single-flight race.
- The replay decision is a pure function unit-tested against `docs/contract/fixtures/identity/logout-replay-cases-v1.json`.

## Consequences

- P2-002/P2-003/P2-004 wire role and API-key grant sources through the engine's ports and must call cache invalidation on every authorization-input mutation. Until P2-004 wires an API-key grant reader, the domain grant adapter answers api-key subjects with the empty grant set — default-deny, the fail-closed direction — rather than an error that could mask as infrastructure failure.
- Every later public mutation endpoint builds its ADR-0011 envelope and calls `idempotency.Service.Do`/`DoTx`; the primitive's contract tests (this task) are the shared evidence base.
- The domain scope-length refinement (64→128) is a persisted-vocabulary change; it alters no stored data and no storage primitive.

## Verification

- `make security SUITE=authorization_matrix` and `make conformance SUITE=authorization_matrix` — matrix rows, inheritance paths, denied scopes, grant union, read/write independence, default denial, cache invalidation, instance-vs-application boundary, P1-005-marker enforcement, on both backends.
- `make conformance SUITE=write_idempotency` — concurrent single-flight replay, payload mismatch 409, own-commit retry (completed lookup before stale checks), secret redaction, scope isolation, clock skew, recovery_required, expiry 410 with no re-execution (including after cleanup), on both backends.
- `make security SUITE=public_logout` — activation and Phase-1 absence, same-revoked-sid+ULID+canonical-payload-hash+original-CSRF-hash replay, non-secret original-status replay, 403 ineligible reason, 409 mismatch, 410 expiry, no session resurrection, on both backends.
- Unit tests: envelope-hash goldens against `docs/contract/fixtures/idempotency/`, logout decision goldens against `docs/contract/fixtures/identity/logout-replay-cases-v1.json`, engine matrix tables, cache invalidation.
