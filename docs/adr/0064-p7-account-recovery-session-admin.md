# ADR 0064: P7-008 authorized account recovery and session administration (SEC-001, SEC-002, CLT-003, API-008, OPS-004)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P7-008
- **Requirements:** SEC-001, SEC-002, CLT-003, API-008, OPS-004
- **Depends on:** P1-003/P1-005 (identity service, sessions, offline bootstrap and recovery, ADR-0018/0019), P2-001 (authorization engine)

## Context

P1-005 delivered the OFFLINE bootstrap and recovery flow: an operator with deployment and database access bootstraps the initial instance administrator and rotates THAT administrator's recovery credential (`BootstrapService.IssueRecoveryCredential` requires the target to be an instance administrator). P7-008 owns the AUTHORIZED path: an authenticated administrator — authorized through the P2-001 engine at the mounting handler — recovers ANY user account and administers sessions, with every public mutation behind the shared API-008 ULID idempotency primitive. The offline bootstrap flow remains excluded from the public surface.

## Decisions

### D-01 — `AccountAdminService` (`internal/identity/admin.go`)

A new service distinct from `BootstrapService`, constructed over the same stores with the SAME recovery-credential HMAC key and hash scheme, so credentials it issues are consumable through the existing `BootstrapService.ConsumeRecoveryCredential` flow (which revokes the user's sessions, rotates the recovery state, issues a replacement, and audits — all atomically). Like `BootstrapService`, it makes no authorization decision: the caller has already authorized the actor through the authorization engine, and the service records the actor in the audit event.

- `ListUserSessions(userID)` returns non-secret metadata only: a 16-hex-char PREFIX of the session id_hash (never the full credential-derived hash), state, and timestamps.
- `RevokeAllUserSessions(actor, target, reason)` revokes every active session of the target and appends `identity.session.admin_revoked` (metadata: target_user_id, reason, revoked_count) in ONE transaction.
- `IssueAccountRecoveryCredential(actor, target)` rotates every previously issued credential to `rotated` (older credentials cannot be consumed), inserts the new credential's keyed hash only, and appends `identity.recovery.credential_issued` (metadata: target_user_id only) in ONE transaction. The raw `bs1_...` credential is returned exactly once. Unlike the offline flow, the target need NOT be an instance administrator.

### D-02 — New audit actions (`internal/identity/audit.go`)

`identity.session.admin_revoked` and `identity.recovery.credential_issued`, both emitted through the durable `TxAuditAppender` port inside the mutation transaction (ADR-0019 section 3: a failing audit append rolls back the mutation). Audit metadata carries stable non-secret identifiers only — never raw credentials, session IDs, or token hashes (ADR-0018 section 6).

### D-03 — API-008 mounting contract

Public mutations mount the service behind the shared idempotency primitive: ULID keys scoped by subject+operation+instance, canonical payload hash, concurrent single-flight, payload-mismatch 409, expiry 410 without re-execution. Secret-producing first responses carry the raw credential exactly once; replays return only the closed non-secret summary (`resourceType`/`resourceId`/`secretRedacted`, canonical CJSONv1) with `SecretRedacted` marked — the secret is never re-derived or re-displayed on replay.

## Consequences

- Account recovery for any user is now an authorized, audited, idempotent operation; the offline bootstrap flow keeps its exclusive instance-administrator scope.
- The composition root wires `AccountAdminService` with the same `NameBootstrapCredential` secret material as `BootstrapService`; mounting handlers enforce instance-administrator authorization through the engine before calling the service.
- Session administration list output is safe to render in an SPA: no credential-derived values leave the service.

## Verification

- `go test ./internal/identity/` — 5 new unit tests (non-secret session listing, revoke+audit, non-admin recovery through the consume flow, credential rotation, audit-failure rollback) on SQLite and PostgreSQL.
- `make security SUITE=account_recovery` — 8 cases on both backends (wrapper `scripts/security/account_recovery.sh`, registered in `SuiteManifest`): authorized recovery revokes sessions, one-time credential, rotation of prior credentials, audit without secret leakage, concurrent single-flight replay, payload-mismatch 409, expiry 410 without re-execution, secret-replay redaction.
