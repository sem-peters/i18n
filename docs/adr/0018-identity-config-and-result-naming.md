# ADR 0018: Identity, configuration aliases, authentication, and result naming

- **Status:** Coordinator rulings for Phase 1 and the API-contract handoff; root adoption and implementation evidence are pending.
- **Date:** 2026-12-22
- **Related requirements (non-exhaustive):** ARC-005, AUTH-001, AUTH-002, AUTH-008, AUTH-009, AUTH-010, API-001, API-008, CLT-004, CLT-005, SEC-001, SEC-002, SEC-003, OPS-004
- **Tasks/Evidence:** P1-001, P1-002, P1-003–P1-005, P2-001, and P7-003 are task references only. P7-003 is explicitly not claimed complete.

## 1. Canonical `resultExpired` and the specification's logical `result_expired`

The approved specification uses `result_expired=true` as logical requirement prose. Section 14 delegates canonical property names, so the canonical API spelling remains **`resultExpired`**, consistent with the existing lowerCamelCase contract. This is an explicit compatibility ruling, not silent drift.

| Representation | Required spelling | Rule |
|---|---|---|
| Canonical JSON/NDJSON, OpenAPI, generated SPA types | `resultExpired` | Required boolean; `result_expired` is not an accepted canonical property. |
| Stable CLI JSON/NDJSON | `resultExpired` | The CLI shares the generated public type; it must not emit a second snake-case field. |
| CLI human/table presentation | `result_expired=true` or `result_expired=false` | Presentation label only, never a machine-schema alias. |
| Specification requirement text | `result_expired=true` | Logical notation mapped one-to-one to canonical `resultExpired: true`. |

The API-contract agent must publish `docs/contract/field-mappings-v1.json` and a golden compatibility fixture named `result-expired-mapping-v1.json`. The test must load the existing job-result-expired replay, prove that `resultExpired` is present and `result_expired` is absent, verify the human label, and prove that no response contains both spellings. Error codes remain snake_case by the separate error-registry convention; this ruling does not rename them.

## 2. Canonical environment names and explicit aliases

Strict loading must recognize the following names **before** rejecting unknown variables. Alias conflicts are startup errors, not silent first-value-wins behavior. If canonical and alias values differ, fail with `environment_alias_conflict`; identical values are accepted with a `deprecated_environment_alias` warning. Effective-config output contains warning codes, never secret values.

### 2.1 Production server

| Canonical name | Meaning | Explicit alias and rule |
|---|---|---|
| `I18N_HTTP__ADDR` | `http.addr` listen address | `I18N_HTTP_ADDR` is a deprecated alias accepted only when the canonical value is absent or identical. |
| `I18N_DATABASE__DSN` | `database.dsn` | `I18N_POSTGRES_DSN` and `I18N_POSTGRES_URL` are deprecated PostgreSQL aliases under the same conflict rule. |
| `I18N_DATABASE__DSN_FILE` | Secret-file replacement for the DSN | Mutually exclusive with a plain DSN at the same precedence layer. |
| `I18N_CONFIG_FILE` | Optional YAML file | Existing canonical name; no alias. |

`POSTGRES_DSN` is **not** a production-server alias; it is reserved for the conformance harness. Unknown `I18N_*` variables fail with `unknown_environment_variable`, except the explicitly reserved namespaces below, which are ignored by the production loader rather than merged into effective server configuration.

### 2.2 Conformance-only names

| Canonical harness name | Reserved aliases and partition |
|---|---|
| `I18N_CONFORMANCE_POSTGRES_DSN` | `I18N_POSTGRES_DSN`, `I18N_POSTGRES_URL`, then `POSTGRES_DSN` are harness-only aliases. Multiple differing values are an `environment_alias_conflict`; production ignores them. |
| `I18N_CONFORMANCE_REQUIRE_POSTGRES` | `I18N_REQUIRE_POSTGRES` is a harness-only boolean alias. |
| `I18N_CONFORMANCE_BACKENDS` | Harness-only backend list; production ignores it. |
| `I18N_CONFORMANCE_SUITE` | Canonical suite selector for parent and child. `I18N_SUITE_SELECTOR` is a deprecated harness alias. |
| `I18N_CONFORMANCE_SUMMARY_FILE` | `I18N_SUMMARY_FILE` is a deprecated harness alias. |
| `I18N_CONFORMANCE_GO_BINARY` | `I18N_GO` is a deprecated harness alias. |
| `I18N_CONFORMANCE_BACKEND` | Child-leg value exactly `sqlite` or `postgres`; never production configuration. |
| `I18N_CONFORMANCE_TEST_HELPER` | Child-process gate; exact value `1` when required by the harness. |

The production loader ignores the explicit `I18N_CONFORMANCE_` prefix. The harness accepts only its documented variables and applies the same alias-conflict rule instead of silently selecting the first DSN.

### 2.3 Benchmark-only names

`I18N_DATASET_HELPER`, `I18N_DATASET_HELPER_RAND`, and `I18N_DATASET_FULL_VALIDATION` belong to the reserved `I18N_DATASET_` benchmark namespace. Production ignores that prefix; benchmark loaders accept only documented names. These variables never alter server configuration or normative benchmark targets.

The API-contract agent must add `docs/contract/fixtures/config/environment-aliases-v1.json` with canonical-only, alias-only, identical-alias, conflicting-alias, unknown-variable, conformance-reserved, and dataset-reserved cases. Root owners must implement the mappings before strict loading; current scaffold use of the old names is compatibility evidence, not approval to skip strict validation.

## 3. SPA session and CSRF contract

### 3.1 Opaque server-side sessions

- Session IDs contain 256 CSPRNG bits; only their SHA-256 hashes are stored. HTTPS uses cookie `__Host-i18n_session`; explicit loopback development uses `i18n_session_dev`. Non-loopback plain HTTP disables interactive cookie authentication.
- Cookies are HttpOnly, `SameSite=Lax`, `Path=/`, with no Domain attribute. HTTPS cookies are Secure and satisfy the `__Host-` rules; the explicitly selected loopback development cookie may omit Secure. Other SEC-003 mode rules remain unchanged.
- Defaults are 7-day idle expiry, 30-day absolute expiry, and 24-hour rotation. Logout, password/recovery changes, disable, and revocation take effect immediately. Session rotation creates a new ID and marks the old ID `rotated`; old-ID reuse revokes the whole session family.
- SPA sessions are opaque and are not JWTs. Authorization grants are evaluated from current server-side state, never from stale token claims.

### 3.2 Session-bound CSRF

- `GET /v1/auth/csrf`, operationId `getCsrfToken`, returns `csrf-token-v1` with `schemaVersion`, `kind`, `token`, and `expiresAt`. The token has 256 random bits, a server-side session-bound hash, and 24-hour rotation.
- Browser mutations require header **`X-I18N-CSRF`** (replacing the skeleton's `X-CSRF-Token`) with the current token, plus same-origin validation and restrictive CORS. The SPA keeps the token only in memory, never localStorage.
- CSRF is required for every cookie-authenticated mutation, including `localLogout` when that route is eventually exposed. API-key bearer authentication does not use the browser CSRF cookie flow.

The API-contract agent must update the security scheme and add `csrf-token-v1.schema.json` plus valid/expired/wrong-session/missing-header golden cases.

## 4. Argon2id and local credentials

Local passwords use Argon2id version 1.3 (`0x13`) from `golang.org/x/crypto v0.62.0` (**selected/approved for P1-003, adoption pending**) with:

```text
memory = 65,536 KiB (64 MiB)
iterations = 3
parallelism = 2
salt = 16 random bytes
derived key = 32 bytes
password = 12–1,024 bytes of exact UTF-8; no trimming or normalization
```

Store the complete versioned PHC string and a keyed password-hash pepper whose key is separate from session, audit, backup, and API-key keys. Verification is constant-time and dummy-hash verification is used for unknown accounts to reduce account enumeration. Parameter changes require a new ADR and login benchmarking on the 2-vCPU/4-GiB reference node; login throttles in ADR 0012 remain in force.

## 5. OIDC and CLI JWT stack

The selected libraries are:

- `github.com/coreos/go-oidc/v3 v3.22.0` for discovery, issuer validation, keys, and ID-token verification.
- `github.com/golang-jwt/jwt/v5 v5.4.0` for CLI access-token signing and verification.

Both are **selected in this ADR, adoption pending and not currently in `go.mod`**. Real consumers must add imports and tidy before P1-004/CLI token implementation.

### 5.1 OIDC flow

- Authorization-code flow only, with exact allowlisted redirect URIs, issuer, client ID, and audience. State and nonce each contain 256 random bits, are single-use, and expire after 10 minutes.
- PKCE uses S256 with a 64-byte random verifier encoded as unpadded base64url and its SHA-256 challenge. Token endpoint calls use confidential-client authentication or protected public-client rules appropriate to the native CLI; client secrets are never placed in SPA source or command arguments.
- Validate signature, issuer, audience, expiry, nonce, and authorized party where applicable, with at most 60 seconds of accepted clock skew. Map identity by the tuple `(issuer, subject)`, not by email alone. Email/profile claims may be mutable metadata.
- Existing users are linked transactionally to the same memberships, roles, grants, and audit history. Disabled users and revoked links fail closed. OIDC state/nonce/PKCE verifier values are hashed at rest and never logged.

### 5.2 CLI access and refresh tokens

- CLI access tokens are RS256 JWTs signed with 3,072-bit RSA keys. Default lifetime is 15 minutes. Required claims are `iss`, `aud`, `sub`, `sid`, `iat`, `nbf`, `exp`, and ULID `jti`; `kid` is a ULID. Issuer and audience are the canonical installation URL.
- Access tokens prove identity/session only. Current authorization scopes are loaded server-side on every request; grants are not embedded as stale token claims.
- `GET /v1/auth/jwks`, operationId `getJwks`, publishes public JWKS values only. Signing-key rotation has a 7-day verification overlap; private keys remain in protected `0600` files or an OS keyring.
- Refresh tokens are opaque 256-bit values with 30-day absolute expiry and rotation on every use. Refresh reuse revokes the entire token family. Refresh tokens are never JWTs and are stored only as keyed hashes.

The API-contract agent must add `jwks-v1.schema.json`, claim-validation goldens, wrong-algorithm/`kid`/issuer/audience/expiry cases, and key-rotation overlap tests. `none` and unexpected algorithms are always rejected.

## 6. Offline bootstrap and recovery

**Ownership and prerequisite:** P1-002 owns the durable audit-schema migration. P1-005's bootstrap/server owner implements the early durable `AuditAppender` and its transactional use before bootstrap success. P2-012 later extends operation-level mutation auditing, and P7-003 separately completes the HMAC chain, checkpoints, compaction, and tamper acceptance. The plan owner must record this early appender prerequisite in coordination evidence without treating it as P7-003 completion.

- Bootstrap remains an explicit offline command for an operator with deployment and database access. There is no default password and no public first-user signup.
- A setup/recovery credential is `bs1_` plus 43 unpadded base64url characters from 256 random bits. Only a keyed hash is stored. Validity is 15 minutes and the credential is single-use.
- Credential states are `issued`, `consumed`, `rotated`, `revoked`, and `expired`. Only `issued` may be consumed. Issuing a replacement moves the old credential to `rotated`; recovery/disable moves relevant credentials to `revoked`; `now >= expiresAt` moves an issued credential to `expired`. Terminal states never return to `issued`.
- Consumption, recovery-state rotation, relevant session revocation, and the minimal durable audit append commit in one database transaction **before** success or a recovery link is returned. Failure rolls back every state change and returns no success. This minimal append satisfies P1-005's audit prerequisite only; the full HMAC chain, checkpoints, compaction, and tamper acceptance in P7-003 remain pending.
- Stable audit action names are `identity.bootstrap.completed`, `identity.bootstrap.recovery_rotated`, `identity.session.rotated`, `identity.session.revoked`, `identity.oidc.linked`, `identity.login.succeeded`, and `identity.login.failed`. Logs contain correlation IDs and non-secret metadata only.

## 7. Public logout is deferred, with narrow post-revocation replay

**Ownership:** P2-001's public logout server owner exposes `localLogout` only after the shared API-008 primitive exists. P1-003's session owner supplies session revocation and CSRF verification primitives. The plan owner coordinates Phase 1 route-absence evidence with P2-001 route activation; this ADR does not edit the plan.

`localLogout` remains in the contract skeleton but must carry `x-deferred-until: "P2-001"` and an explicit description that no Phase 1 handler may expose it. First execution requires instance-scope `Idempotency-Key`, current session revocation, and `X-I18N-CSRF` for cookie authentication.

A completed logout has one narrow replay exception after self-revocation; otherwise the normal rule that current authentication precedes replay would make the result unreachable:

- Replay is allowed only when the record's `revocationReason` is exactly `self_logout`, the caller proves the same revoked session ID (`sid`), and the idempotency ULID, canonical payload hash, and original CSRF-token hash all match the completed record within configured retention. Administrative disable, security revocation, rotation-family revocation, and every other revocation reason are not eligible.
- This proof authorizes only the `localLogout` replay lookup. It does not authenticate any other endpoint, restore a session, rotate a token, or issue a new CSRF token. Other resources still reject the revoked session.
- Replay returns the original status with `Idempotency-Replayed: true` and the existing closed non-secret summary (`resourceType: "session"`, non-secret session key ID, `state: "revoked"`, and `summary.secretRedacted: true` when a capability was present). It returns no session token, refresh token, CSRF token, recovery link, or new cookie and never resurrects the session. Clearing the already-revoked browser cookie is permitted but not required.
- A different sid, payload, or CSRF hash returns 409; an expired associated ULID returns 410; an ineligible revocation reason returns 403. No replay path may return a reusable secret.

Required goldens are `logout_replay_after_self_revocation_non_secret`, `logout_replay_rejected_after_admin_revocation`, `logout_replay_different_sid_or_payload_409`, `logout_replay_expired_410`, and `logout_replay_does_not_resurrect_session`. Phase 1 route-absence tests must prove that logout is not publicly reachable; a contract-only OpenAPI path is not implementation evidence.

## 8. Required compatibility artifacts

The API-contract agent should add the environment-alias and result-naming fixtures named above, `csrf-token-v1.schema.json`, `jwks-v1.schema.json`, session/CSRF/Argon2id/OIDC/bootstrap golden matrices, the `x-deferred-until` logout marker, and the narrow post-self-revocation replay fixtures in section 7. Any future confirmation-token replay, if separately approved after the revision-domain and phase/DEP hold is lifted, would use `summary.secretRedacted`, not a new v1 marker. Acceptance manifests must contain specification requirement IDs only; task IDs belong in separate Tasks/Evidence fields. No artifact may claim that selected-but-unadopted libraries are present in `go.mod` or that P7-003 is complete.
