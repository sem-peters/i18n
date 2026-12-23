# ADR 0021: CLI device authorization and token contract

- **Status:** **Decided contract-only increment.** Routes and schemas are public-contract inputs, not evidence that a handler, generated client, database migration, or acceptance test exists. All new CLI server routes remain contract-only until their assigned implementation task and evidence are complete.
- **Date:** 2026-12-22
- **Related requirements (non-exhaustive):** API-001, API-008, AUTH-001, AUTH-002, CLT-002, CLT-004, CLT-005, SEC-001, SEC-003, SEC-004
- **Tasks/Evidence:** P0-003, P1-003, P1-004, P1-005, P2-001, and P2-011 are ownership/dependency references only. No task or requirement is marked complete.
- **Controlling relationships:** ADR-0019 remains the controlling handoff; ADR-0018 supplies identity, session, CSRF, OIDC, JWT, and logout rules; ADR-0010 supplies route/registry conventions; ADR-0011 supplies API-008. This ADR adds only the CLT-005 device/token decisions and the explicit ownership clarification below. ADR-0017 remains non-normative background. No generic deletion, incarnation, or ABA route is introduced.

## 1. Ownership and phase activation

The ownership assignment is deliberate and does not move server work into the CLI task:

| Task | Phase | Assigned responsibility and boundary |
|---|---:|---|
| P1-003 | 1 | Local account, Argon2id, opaque SPA session, and CSRF primitives only. Its existing prohibition on a public CLI server identity endpoint remains unchanged. The existing SPA variant of `localLogin` belongs here. |
| P1-004 | 1 | Browser OIDC authorization-code flow, state/nonce/PKCE, and external-identity linking primitives only. Its existing prohibition on CLI device/token/refresh/revocation server endpoints remains unchanged. It does not activate the CLI variant of `localLogin`, device routes, CLI status, CLI refresh/revocation, or the local `getJwks` route. |
| P1-005 | 1 | Early durable `AuditAppender` and identity-audit integration prerequisite for later token audit emission. It exposes no CLI route. |
| **P2-001** | **2** | **Server HTTP activation owner assigned by this contract** for `getJwks`, the CLI variant of `localLogin`, every new route in section 2, and the browser verification presentation at the verification URI. P2-001 already owns deferred `localLogout`; that route and its narrow replay remain separate and unchanged. Plan-owner ratification must add explicit dependencies on P1-003, P1-004, P1-005, P1-006, and P1-009 and direct evidence links for CLT-005, SEC-001, and SEC-003. This increment does not edit plan files or check the task; until that ratification, implementation remains blocked even though the public contract and proposed owner are precise. |
| P2-011 | 2 | Native `i18nctl` login/logout/status/profile and protected token-storage behavior only, using these public contracts. It implements **no server identity/HTTP handler**. Its existing DEP remains exactly `P1-004, P2-004, P2-009`; P2-001 is reached transitively through P2-009, so no new task or dependency edge is needed. |

`GET /v1/auth/jwks` is therefore a **P2-001** public-server responsibility, not an unowned Phase 1 route and not an external-IdP discovery document. Browser OIDC still obtains the external provider's keys through ADR-0018 discovery. The local JWKS route publishes only the first-party CLI access-token verification keys.

Every new operation carries `x-deferred-until: "P2-001"` and `x-implementation-owner: "P2-001"`. `getJwks` carries the same markers. The existing `localLogin` operation instead has variant-specific ownership: SPA=P1-003 and CLI=P2-001; a Phase 1 SPA login must not enable the CLI variant. The verification URI has no second unowned UI route: P2-001 owns the browser presentation at the same verification endpoint, using the same session and CSRF rules. P2-011 only displays or opens that URI.

## 2. Exact routes and operationIds

The registry in ADR-0010 and `api/openapi/v1/openapi.json` are updated together. There are seven new operationIds (60 total, formerly 53); `localLogin` is an existing operation with a new explicit variant, not a second operationId.

| Method and path | operationId | Authentication and API-008 class | Activation |
|---|---|---|---|
| `POST /v1/auth/login` | `localLogin` (existing) | Public login; SPA cookie variant or CLI token variant selected as below; login-exempt | SPA P1-003; CLI variant P2-001 |
| `POST /v1/auth/oidc/device-codes` | `createDeviceCode` | Public native-client device authorization with S256; OIDC/login-exempt | P2-001 |
| `GET /v1/auth/oidc/device-codes:verify` | `getDeviceVerification` | Current SPA session; read-only verification metadata; OIDC/read-exempt | P2-001 |
| `POST /v1/auth/oidc/device-codes:verify` | `approveDeviceCode` | Current SPA session plus `X-I18N-CSRF`; OIDC-exempt, no API-008 key | P2-001 |
| `POST /v1/auth/oidc/token:poll` | `pollDeviceToken` | Public device grant plus device code and S256 verifier; OIDC-exempt, no API-008 key | P2-001 |
| `POST /v1/auth/oidc/token:refresh` | `refreshCliToken` | Public first-party CLI refresh grant; login/OIDC token-flow-exempt, no API-008 key | P2-001 |
| `POST /v1/auth/oidc/token:revoke` | `revokeCliToken` | Public first-party CLI refresh-token revocation; login/OIDC token-flow-exempt, no API-008 key; also the server side of CLI logout | P2-001 |
| `GET /v1/auth/cli/status` | `getCliTokenStatus` | CLI access-token bearer; authenticated read, no API-008 key | P2-001 |
| `GET /v1/auth/jwks` | `getJwks` (existing) | Public read of public verification keys only | P2-001 |
| `POST /v1/auth/logout` | `localLogout` (existing) | **Unchanged:** instance `Idempotency-Key`, session/CSRF, narrow post-`self_logout` replay | **Deferred until P2-001 exactly as ADR-0018 states** |

The `/v1/auth/oidc/token:*` routes are first-party authorization-server token-family routes. Local CLI login and OIDC device login issue the same kind of first-party CLI family, so both use these refresh/revocation routes; no external IdP refresh token is accepted. The path prefix does not make local passwords an OIDC flow.

The colon action suffixes follow ADR-0010. RFC 8628 grant names and wire fields, rather than the URL spelling, define the standard device flow. The verification URI is the canonical installation URL plus `/v1/auth/oidc/device-codes:verify`; `verification_uri_complete` adds the RFC 8628 `user_code` query parameter. That one OAuth wire query name is an explicit exception to the usual lowerCamelCase query convention; the canonical JSON approval body uses `userCode`.

## 3. Wire formats, schemas, and secret boundaries

### 3.1 OAuth wire versus canonical JSON

The device authorization and token endpoints use `application/x-www-form-urlencoded` requests and `application/json` OAuth responses. Their snake_case names (`device_code`, `user_code`, `grant_type`, `access_token`, `refresh_token`, `expires_in`, and the OAuth error fields) are intentional RFC wire names, not CJSONv1 aliases. Canonical browser/status/CLI documents use `application/vnd.i18n.canonical+json; schema=1`, `schemaVersion: 1`, a `kind`, and lowerCamelCase properties. A CLI maps the OAuth wire response into protected storage and emits only the redacted `cli-token-output-v1` shape; it never prints the token issuance response as stable output.

Normative schemas are:

- `device-code-request-v1.schema.json` and `device-code-v1.schema.json`;
- `device-verification-request-v1.schema.json`, `device-verification-response-v1.schema.json`, and `device-approval-response-v1.schema.json`;
- `device-token-request-v1.schema.json`, `token-response-v1.schema.json`, and `token-error-v1.schema.json`;
- `refresh-token-request-v1.schema.json`, `refresh-token-v1.schema.json`, `token-revocation-request-v1.schema.json`, and `token-revocation-response-v1.schema.json`;
- `local-token-login-v1.schema.json`, `access-token-v1.schema.json`, `token-status-v1.schema.json`, and `cli-token-output-v1.schema.json`.

The parsed form schemas describe the decoded form object; they do not redefine form encoding as JSON. Unknown form fields, `client_secret`, repeated singleton fields, and unknown JSON properties are rejected. OAuth protocol errors use `token-error-v1`; deployment/policy and browser verification errors use the existing versioned i18n structured error envelope. Error messages are fixed and never echo credentials or provider responses.

### 3.2 Request and response shapes

| Operation | Required input | Success output |
|---|---|---|
| `createDeviceCode` | Form `client_id=i18nctl`, `code_challenge` (43 unpadded base64url characters), `code_challenge_method=S256`; optional `scope=openid` | `device_code`, `user_code`, `verification_uri`, `verification_uri_complete`, `expires_in=900`, `interval=5`, optional `scope` |
| `getDeviceVerification` | Session cookie and singleton `user_code` query | Canonical `schemaVersion`, `kind=device-verification`, `clientId`, `state`, `expiresAt`, `interval`, `verificationUri`, `secretRedacted=true`, optional `scope`; no code or token |
| `approveDeviceCode` | Session+CSRF and canonical `schemaVersion`, `kind=device-verification`, `userCode`, `decision=approve|deny` | Canonical `kind=device-approval`, the decision/state and the same non-secret metadata; no token |
| `pollDeviceToken` | Form `grant_type=urn:ietf:params:oauth:grant-type:device_code`, `device_code`, `client_id=i18nctl`, `code_verifier` | OAuth `access_token`, `token_type=Bearer`, `expires_in`, `refresh_token`, `refresh_expires_in`, `refresh_expires_at`, optional `scope` |
| `refreshCliToken` | Form `grant_type=refresh_token`, `refresh_token`, `client_id=i18nctl` | The same OAuth token success shape, with a newly rotated refresh token and unchanged family expiry |
| `revokeCliToken` | Form `token` (an `rt1_` refresh token), `token_type_hint=refresh_token`, `client_id=i18nctl` | HTTP 200 `{"status":"accepted","secretRedacted":true}`; unknown well-formed tokens receive the same acknowledgment |
| CLI variant of `localLogin` | Ordinary JSON `email`, `password`, `flow=cli`, `clientId=i18nctl` | The same OAuth token success shape; no `Set-Cookie` |
| SPA variant of `localLogin` | Existing `email`/`password` body with no `flow` | Existing non-secret `LocalLoginResponse` and protected session cookie; no token fields |
| `getCliTokenStatus` | `Authorization: Bearer <access_token>` | Canonical current `user`, `session` (`familyId`, `sid`, `state`, access/refresh expiries, generation), and `secretRedacted=true` |

The CLI password remains exact UTF-8 with no trimming or normalization and the ADR-0018 12–1,024-byte rule. Passwords, device codes, user codes, complete verification URIs, PKCE verifiers, access tokens, and refresh tokens are never accepted as command-line arguments, written to logs, included in error details, or returned by status/revocation/logout. Device and refresh credentials are stored only as keyed hashes. Access and refresh tokens are written directly to the OS keyring or a 0600 file in a 0700 directory; stable CLI output contains only `secretRedacted: true` metadata.

## 4. Device authorization state machine

### 4.1 Credentials and fixed limits

- `device_code` is `dc1_` plus 43 unpadded base64url characters from 256 CSPRNG bits. It is opaque and exact; no normalization is permitted.
- `user_code` is twelve Crockford Base32 characters in `XXXX-XXXX-XXXX` form (60 bits), using the alphabet in the schema. The verification UI may normalize only ASCII case and omitted hyphens before the keyed-hash lookup; the canonical JSON schema emits the uppercase grouped form. Unknown codes receive 404 `resource_not_found` and failed verification attempts are subject to the login/IP buckets in ADR-0012.
- The native client is the public first-party client `i18nctl`; no client secret exists. The CLI generates a 64-byte CSPRNG PKCE verifier (86 unpadded base64url characters), and the server stores only the S256 challenge binding. The token poll must prove the verifier before device state is revealed.
- Device lifetime is exactly **900 seconds**. Initial interval is **5 seconds**. A `slow_down` response increases the current interval by **5 seconds**, capped at **60 seconds**, and sets the next allowed poll from the server's current time. Expiry uses `now >= expiresAt` and the server clock, never the CLI clock.
- A device record has at most **240 total poll requests** and **20 `slow_down` responses**. Exceeding either ceiling revokes the device record and returns 400 `invalid_grant` with a fixed restart-required message; subsequent polls cannot issue tokens. ADR-0012 global/IP/login buckets and `Retry-After` remain independently applicable.

### 4.2 States and transitions

Device states are `pending`, `approved`, `denied`, `consumed`, `expired`, and `revoked`.

| Current state | Event | Required transition/result |
|---|---|---|
| `pending` | Valid verification GET | Remain `pending`; return non-secret metadata. A GET never approves or consumes the code. |
| `pending` | Authenticated+CSRF `approve` | Atomically bind the current active user and become `approved`. |
| `pending` | Authenticated+CSRF `deny` | Become `denied`; no token family is created. |
| `pending` | `now >= expiresAt` | Become `expired`; polling returns `expired_token`, approval returns 409 `resource_conflict`. |
| `approved` | Valid poll with correct verifier | Atomically become `consumed` and issue exactly one CLI family. Concurrent polls have one winner; losers receive `invalid_grant`. |
| `approved`/`pending` | Same repeated decision by the same user | Return the current non-secret state as a no-op; never issue a second family. A conflicting decision or different user receives 409/403 and does not change state. |
| `denied` | Poll | Return 400 `access_denied`; terminal. |
| `consumed` | Any later poll | Return 400 `invalid_grant`; never replay the original access/refresh response. |
| `revoked` | Poll or approval | Return 400 `invalid_grant` on poll or 409 `resource_conflict` on approval; terminal. |
| `expired` | Poll or approval | Return `expired_token` on poll or 409 on approval; terminal. Cleanup may later make an unknown code `invalid_grant`, never valid again. |

Disabling a user, administrative revocation, or a failed identity link fails closed and revokes the affected pending/approved device record. Those security reasons are not exposed as `access_denied`; that code is reserved for the user's explicit denial.

### 4.3 Poll precedence and OAuth errors

After transport mode, form/schema validation, client ID, device-code hash lookup, and PKCE verification, evaluate the device state and ceilings in this order: terminal state/expiry, poll ceiling, interval, then pending/approved outcome. Invalid client/verifier input never reveals whether a code is pending or approved.

| Condition | HTTP and OAuth error | Client behavior |
|---|---|---|
| Valid code is not approved | 400 `authorization_pending` | Wait the current interval; this is not a generic network retry. |
| Poll arrives before `nextPollAt` | 400 `slow_down`, with the new `interval` | Increase the wait to the returned interval; never poll again immediately. |
| Pending code reaches `now >= expiresAt` | 400 `expired_token` | Stop and start a new device flow. |
| User explicitly denied | 400 `access_denied` | Stop; do not retry the same code. |
| Consumed, revoked, unknown, bad verifier, or ceiling exceeded | 400 `invalid_grant` (or 401 `invalid_client` for a wrong client) | Stop or restart as appropriate; never replay secrets. |
| Malformed form/unsupported grant or scope | 400 `invalid_request`, `unsupported_grant_type`, or `invalid_scope` | Correct the request or restart; permanent 4xx is not retried. |
| Temporary service failure | 500 `server_error` or 503 `temporarily_unavailable`; 429 uses the existing `rate_limited` envelope and `Retry-After` | Apply the bounded retry rule below. |

A successful poll response is deliberately **not replayable**. If it is lost, polling the consumed device code cannot recover its secrets. The CLI must persist the response atomically before another operation; if it did not receive the refresh token, it must reauthenticate.

## 5. Local login, status, refresh, revocation, and logout

### 5.1 Local CLI login

The existing `localLogin` route has two closed variants. No `flow` means the existing SPA email/password cookie flow. `flow:"cli"` plus `clientId:"i18nctl"` selects local CLI token issuance and returns the OAuth token success shape without a cookie. Other `flow` values and mixed variant fields are rejected. Both variants are login-exempt from API-008; a supplied `Idempotency-Key` is rejected as not applicable rather than silently creating a replay record. A retry can create an independent session/family, so the CLI does not blindly retry an ambiguous login and replaces a named profile only after a complete success response is durably stored.

### 5.2 Access tokens and refresh families

- Access tokens are compact RS256 JWTs signed with 3,072-bit RSA keys. The default lifetime is **900 seconds**, with `exp = min(iat + 900, floor(familyExpiresAt/1000))`; no token is issued when the remaining family lifetime cannot produce a positive lifetime. `nbf=iat`, and `expires_in=exp-iat`. The required claims are exactly `iss`, `aud`, `sub`, `sid`, `iat`, `nbf`, `exp`, and ULID `jti`; header `alg=RS256`, `typ=JWT`, and ULID `kid` are required. `iss` and `aud` are the canonical installation URL. `none`, unexpected algorithms, wrong issuer/audience/key, and invalid time claims fail closed; ADR-0018's 60-second OIDC/JWT clock-skew and seven-day key-verification overlap remain applicable.
- `sid` is a non-secret server-side CLI family/session key ID, stable across refresh generations. Access tokens prove identity/session only. Current user state, family state, and authorization grants are loaded server-side on every request; no grant or scope claim is trusted from the JWT.
- Refresh tokens are opaque `rt1_` plus 43 unpadded base64url characters from 256 CSPRNG bits, never JWTs, and stored only as keyed hashes. Family absolute expiry is **2,592,000 seconds (30 days)** from family creation. Rotation never extends it. `refresh_expires_at` is that absolute instant and `refresh_expires_in=ceil((familyExpiresAt-now)/1000)`; expiry uses `now >= familyExpiresAt`.
- A refresh token has `active`, `rotated`, `revoked`, and `expired` states. A successful refresh atomically marks the presented active token `rotated`, increments the family generation, creates one new active token, and issues a new access token with the same `sid` and family expiry. Older access tokens may remain valid only until their own `exp` while the family is active; family revocation or user disable rejects them immediately.
- Presenting a `rotated` token to refresh again is reuse: revoke the **entire family and `sid`**, reject all its access tokens immediately, return 400 `invalid_grant`, and issue no replacement. `revoked` and `expired` are terminal and never transition back to active. Refresh expiry returns `invalid_grant` (not the device-specific `expired_token`).
- Refresh calls must be serialized per named profile. Concurrent rotation has one atomic winner; a loser presenting the old token follows the reuse rule. The CLI persists the new refresh token before using it again and never automatically retries an ambiguous refresh after a timeout, 5xx, or lost response. Only a failure proven to occur before transmission may be retried, at most once; otherwise status/reauthentication is required.

### 5.3 Status command

`getCliTokenStatus` accepts only an access token, never a refresh token. It returns current non-secret user/family metadata and no grants or reusable secrets. The CLI selects one named profile locally; profile names are never server identity subjects and profiles never share token caches.

If status returns 401 `token_expired`, the CLI may make **one** refresh attempt, atomically store the rotated response, and retry status once. Confirmed `invalid_grant`, revocation, or family expiry produces `reauthentication_required` and erases the confirmed-dead local credentials. Network/5xx uncertainty retains protected credentials and reports a retryable unknown status; it does not falsely report logout.

### 5.4 Revocation and CLI logout

CLI `logout` calls `revokeCliToken` with the selected profile's current refresh token, not `localLogout`, not an access token, and not a CSRF cookie flow. Revocation atomically revokes the family/`sid` when the token is known. Repeating revocation, including after a lost response or with a rotated token, is a safe domain-level no-op/acknowledgment and never rotates or issues a token. Unknown well-formed tokens receive the same 200 acknowledgment to avoid enumeration; malformed requests receive 400 `invalid_request`.

Only an accepted revocation response permits the CLI to erase the profile's tokens and emit `logged_out`. A repeated local logout after logged-out is a local no-op. Network/5xx failure after the ADR-0012 bounded retries leaves the profile in `logout_pending` with protected credentials intact and a retryable error; it never claims server revocation. CLI revocation uses a distinct `cli_logout`/token-revocation audit reason and creates no SPA `self_logout` record.

The existing `localLogout` remains deferred until P2-001, requires instance `Idempotency-Key` and `X-I18N-CSRF`, and retains only ADR-0018's narrow same-revoked-`sid`+ULID+payload-hash+original-CSRF-hash replay for revocation reason exactly `self_logout`. CLI revocation neither qualifies for nor changes that exception, and no replay returns a cookie, CSRF token, access token, refresh token, or resurrected session.

## 6. Retry ceilings

ADR-0012's general ceiling is **3 retries / 4 attempts total**, with its published backoff/jitter and `Retry-After` rules. CLT-005 narrows it as follows:

| Flow | Allowed retry behavior |
|---|---|
| Device creation and local login | Retry only network errors, 429, and 5xx, at most 3 retries; permanent 4xx is final. A repeated device creation returns a fresh independent code, and the CLI uses only the latest complete response. Ambiguous login success is not blindly retried. |
| Device polling | OAuth `authorization_pending` and `slow_down` are state responses, not network retries. Network/429/5xx receives at most 3 consecutive retries with backoff and the device interval/`Retry-After` honored; the 240-poll and 20-slow-down ceilings still apply. Permanent OAuth 4xx is final. |
| Refresh | No automatic retry after transmission, timeout, 5xx, or a lost rotation response because rotation may have committed. Only a pre-transmission failure may be retried once. Old-token reuse revokes the family. |
| Revocation/logout | Network/429/5xx may use at most 3 retries because revocation is domain-idempotent and returns no secret. Permanent 4xx is final; logout remains pending rather than falsely succeeding. |
| Status | One refresh and one status retry after access-token expiry only, as section 5.3 states. |

## 7. Deployment-mode restrictions

| Mode | CLI local/OIDC device login, poll, refresh, status, and revocation | Additional rule |
|---|---|---|
| HTTPS with TLS 1.2+ | Supported | Canonical installation URL and exact OIDC redirect allowlists remain mandatory. |
| Explicit loopback HTTP development | Supported only for an explicitly selected loopback installation URL | SPA cookies may omit Secure but retain HttpOnly/SameSite/CSRF; no non-loopback verification or redirect URI is accepted. |
| Non-loopback plain HTTP | **Disabled with 403 `insecure_transport`** for all CLI user-token flows listed above | API-key access is allowed only by the same explicit insecure opt-in. A local CLI may erase a profile locally but must report that server revocation was not confirmed; it must not claim a server logout. |

The mode check occurs before credential verification or device-state disclosure. No flow downgrades HTTPS, sends a refresh token to a different host, or accepts a verification URI outside the canonical installation origin.

## 8. API-008 exemption and safe replay mapping

| Operation/flow | API-008 mapping | Replay/retry safety |
|---|---|---|
| Existing `localLogin`, `oidcStart`, `oidcCallback`, and offline bootstrap | Existing login/OIDC/offline-bootstrap exemptions; no public bootstrap route is added here | No API-008 record or replay headers. Login retry semantics are explicit above; credentials are never retained in replay metadata. |
| `createDeviceCode`, `getDeviceVerification`, `approveDeviceCode`, `pollDeviceToken` | OIDC device-flow exemption; **no `Idempotency-Key` parameter and no API-008 record** | Device state transitions, atomic approval/consume, and single-use codes provide safety; successful token responses are never replayed. |
| `refreshCliToken`, `revokeCliToken` | Exempt specifically as part of the first-party login/OIDC token lifecycle, not as a general resource-mutation exemption; **no `Idempotency-Key`** | Refresh rotation/reuse family revocation and idempotent revocation provide safety. No secret-returning replay exists. |
| `getCliTokenStatus`, `getJwks` | Reads; no key | Current server-side state only; no secret metadata. |
| `localLogout` | **Not exempt and still deferred until P2-001** | Existing instance key, CSRF, and narrow `self_logout` replay are unchanged. |
| Every other public resource mutation | Existing ADR-0010/0011 rules remain unchanged | No CLT-005 route weakens ULID, canonical hash, single-flight, 409, 410, or non-secret replay requirements. |

On every exempt token endpoint, `Idempotency-Key` is not required and must not be silently honored: a supplied header receives 400 `invalid_request` on OAuth wire endpoints or 400 `validation_failed` with reason `idempotency_not_applicable` on canonical/local endpoints. No `Idempotency-Replayed`, `Idempotency-Payload-Hash`, or `Idempotency-Expires-At` header is emitted. This makes accidental generic-client middleware visible instead of creating a false replay guarantee.

## 9. Verification and remaining implementation work

The new Perl contract-model test and golden fixtures validate schema shapes, exact expiry/interval boundaries, device transitions, refresh rotation/reuse, revocation/logout interaction, redaction, deployment modes, operation/registry agreement, and API-008 header absence. They are synthetic contract models only, not cryptographic, running-server, dual-database, generated-client, or acceptance evidence.

Remaining implementation owners/blockers are plan-owner ratification of the P2-001 ownership/DEP/REQ assignment and subsequent traceability-report regeneration, the P2-001 server routes and browser verification presentation, P2-011 native CLI/storage behavior, adoption of the selected OIDC/JWT libraries, production migrations and dual-database security/conformance tests, and generated-client checks. No plan file was edited by this increment, and no handler or task completion is claimed by this ADR.
