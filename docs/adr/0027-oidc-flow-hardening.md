# ADR-0027: OIDC Flow Hardening (P1-004 Review Round 2)

## Status: Accepted (P1-004 review round 2)
## Date: 2026-12-22

## Context
Round-2 review of P1-004 (browser OIDC sign-in) found eight blocking gaps.
This ADR ratifies the decisions taken to close them. Two decisions amend
ADR-0018 section 5.1 explicitly; the rest are implementation hardening within
the existing contract.

## Decisions

### D1: Deterministic PKCE verifier derivation amends ADR-0018 section 5.1
ADR-0018 section 5.1 specifies "a 64-byte random verifier" and "OIDC
state/nonce/PKCE verifier values are hashed at rest". The P1-004
implementation derives the verifier deterministically instead:
`verifier = base64url(HMAC-SHA512(serverKey, "oidc-pkce" ‖ state))`, 64 bytes
as 86 unpadded base64url characters, with the S256 challenge computed per RFC
7636. **Decision:** the derivation is ratified as an amendment to ADR-0018
section 5.1. Rationale: the verifier is never stored at rest (stronger than
"hashed at rest" — there is nothing to leak), it is recomputed from the
single-use state at callback time, and a per-boot random server key keeps it
unpredictable to attackers. A restart invalidates only in-flight flows (the
recomputed verifier no longer matches, the exchange fails closed, and the
user restarts the flow), never stored credentials. The state itself remains
256 random bits, single-use, 10-minute expiry, stored only as a SHA-256 hash.
The derivation key must be at least 32 bytes and is held separately from the
password-hash pepper; durable key management arrives with P1-005.

### D2: Flow-binding cookie closes the login-CSRF gap
Review found the flow used state as a bearer token: an attacker who captured
a callback URL could send it to a victim, who would receive a session for the
attacker's identity. PKCE does not prevent this because the server derives
the verifier from state. **Decision:** the start leg sets a short-lived
flow-binding cookie carrying an independent random value; only its SHA-256
hash is stored with the flow row. The callback must present the cookie, and
the binding is compared in constant time **before** any provider call, so a
replayed callback URL costs nothing upstream. Cookie contract: `__Host-`
prefixed and `Secure` in HTTPS mode (plain dev name without `Secure` in the
explicit loopback-http mode), `HttpOnly`, `SameSite=Lax` (the callback is a
top-level GET navigation from the provider, which Lax accompanies), `Path=/`,
no `Domain`, `Max-Age` equal to the 10-minute flow lifetime, and cleared on
every callback response. A missing cookie presents the empty value, whose
hash never matches a stored binding hash; the failure is indistinguishable
from other credential failures at the HTTP boundary (401) and records the
`binding_mismatch` audit reason.

### D3: Rate-limit bucket split
The OIDC start route charges a dedicated per-IP bucket
(`defaults-v1.json` `rateLimits.oidcStartPerIp`, 60/min burst 20, configurable
as `auth.oidc.startRateLimit.*`) so anonymous redirect generation cannot
exhaust the shared login bucket. The callback charges the shared
`auth.loginRateLimit` per-IP bucket, closing the review's DoS finding that
each anonymous callback cost a database transaction. Both routes charge
**before** the Idempotency-Key rejection, matching the P1-003 F11 ordering.

### D4: Flow-state janitor bounds abandoned-flow growth
Flow rows are deleted on consume, but abandoned flows would otherwise persist
forever. **Decision:** a janitor runs one cleanup at boot and then every 5
minutes (`identity.DefaultOIDCFlowStateJanitorInterval`), deleting
`oidc_flow_states` rows whose `expires_at <= now()` (the index already
exists). Expiry is evaluated with the service clock; ticks use the real
clock. Cleanup failures are logged and never stop the loop. The janitor is
wired in `cmd/server` on the long-lived run context, not the startup context.

### D5: Browser-facing callback failures render HTML
Raw JSON rendered to a browser on every callback failure was a UX finding.
**Decision:** callback errors are Accept-negotiated — navigations sending
`Accept: text/html` receive a minimal fixed-message HTML page with a strict
CSP (`default-src 'none'; base-uri 'none'; form-action 'none';
frame-ancestors 'none'`), `Cache-Control: no-store`, and `nosniff`; every
other client keeps the contract JSON error envelope with the same status and
code. Messages never echo provider descriptions or request material. The SPA
auth UI may wrap these pages in a later phase. 503 responses direct the user
to restart the sign-in flow because the state is consumed on first
presentation, so retrying the same callback URL cannot succeed.

### D6: Provider HTTP client is time-bounded
**Decision:** the OIDC provider client (discovery, JWKS, token exchange)
carries a 15-second timeout by default, and production wiring injects an
explicit `&http.Client{Timeout: 15 * time.Second}` at the composition root so
a hung provider cannot hold callback goroutines indefinitely.

## Implementation notes (recorded at acceptance)
- The concurrent link-race test exposed a real Postgres bug in the
  unique-violation classification branch of `LinkIdentity`: after a unique
  violation Postgres aborts the whole transaction (SQLSTATE 25P02), so the
  re-read must run **outside** the aborted transaction. The classification
  now runs after rollback against the database handle, with one retry when
  the racing winner rolled back. No silent identity re-pointing is possible:
  a late link for a different user always returns
  `ErrOIDCIdentityConflict`.
- `providerUrl` now refuses fragment and userinfo components exactly like
  `redirectUri`; both URLs are embedded in browser-facing redirects.
- The PKCE derivation key option takes a defensive copy; keys shorter than
  32 bytes are refused at construction.
- Malformed token-endpoint success bodies audit as `id_token_invalid`, not
  `token_exchange_rejected`.
- Enabling OIDC before P1-005 logs a startup warning: identity linking has
  no production caller until P1-005 bootstrap, so every sign-in fails with
  403 `identity_not_linked` until an operator links an external identity.

## Consequences
- ADR-0018 section 5.1 reads as amended by D1 (deterministic derived
  verifier, never stored) and extended by D2 (flow-binding cookie).
- Operators enabling OIDC before P1-005 must expect all sign-ins to fail
  until linking arrives; the warning is logged at startup and documented in
  `docs/configuration.md` and `docs/operations.md`.
- The audit fixture's `identity.oidc.login.failed` reasons list gains
  `binding_mismatch`.
