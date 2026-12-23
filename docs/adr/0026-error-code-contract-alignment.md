# ADR-0026: Error-Code Contract Alignment (P1-003 Review Round 2)

## Status: Accepted (coordinator decisions, P1-003 review round 2)
## Date: 2026-12-22

## Context
Round-2 review of P1-003 found four contract-alignment gaps between the
identity implementation and the normative error/ADR baseline
(`docs/contract/error-codes-v1.json`, ADR-0012), plus one audit-contract gap.
The round-1 review direction on two of these was incorrect; the ADR and the
error registry are normative and decide.

## Decisions

### D1: Derivation saturation returns 503 `overloaded` (not 429)
ADR-0012 states: "Concurrency saturation returns 503 `overloaded` with
`Retry-After: 1`." The registry defines `overloaded` (503, retryable,
Retry-After required) as "A concurrency or resource limit is saturated" —
exactly the `DerivationLimiter` case. The round-1 review direction of 429
`rate_limited` was incorrect: `rate_limited` is defined for token-bucket
throttling ("An HTTP token bucket has insufficient tokens"), not concurrency
saturation. **Decision:** `ErrDerivationSaturated` maps to 503 `overloaded`,
retryable=true, `Retry-After: 1`, amending the round-1 direction.

### D2: Infrastructure/storage errors return 503 `database_unavailable`
The registry defines `internal_error` (500) as retryable=false and
`database_unavailable` (503, retryable, Retry-After required) as "The
database is temporarily unavailable" — the purpose-built code for storage
failures. Emitting 500 `internal_error` with retryable=true contradicted the
registry and was internally inconsistent across call sites.
**Decision:** a storage-failure sentinel (`ErrStorageUnavailable`) marks
driver/transaction/stored-row failures at the store layer; all four HTTP
call sites (login, CSRF issuance, session authentication, CSRF enforcement)
map it to 503 `database_unavailable`, retryable=true, with `Retry-After: 5`
(a conservative hint within the contract's `retryAfterMaxMs` of 60000; the
registry mandates presence, not a value). 500 `internal_error` with
retryable=false is reserved for truly unexpected errors.

### D3: Rate-limiter eviction at the cardinality cap is O(1)
At the 100k-entry cap, insertion previously ran a full idle sweep plus an
oldest-entry scan under the global mutex (~2 ms/op measured) — a CPU
denial-of-service vector. **Decision:** eviction at the cap removes one
arbitrary entry in O(1) (Go map iteration starts at a random bucket, so the
first entry encountered is a random choice). Random eviction was chosen over
fail-closed rejection of new keys: rejecting new clients at the cap would
let a spray attacker deny service to every new IP, while random eviction
keeps the endpoint available (an evicted client merely gets a fresh bucket;
the cap is a memory-safety bound, not a per-client guarantee). The redundant
full sweep on the insertion path was removed; idle eviction remains with the
amortized periodic sweep. Evidence: `BenchmarkLoginRateLimiterAtCap`
measures ~171 ns/op at the cap.

### D4: Rotation-family-reuse emits its audit event at the detection point
The fixture contracts `identity.session.revoked` with reason
`rotation_family_reuse`, but the path applying that reason
(`SessionStore.Validate` → family revocation) had no recorder access, so the
event would be silently absent once P1-005 wires durable emission.
**Decision:** the audit recorder is threaded into the session store
(`WithSessionAuditRecorder`, wired by `NewService`); the reuse path emits
`identity.session.revoked` with reason=`rotation_family_reuse`, scope=`family`
— only when the call actually revoked rows, so repeated presentations of the
same rotated ID do not re-emit. Consistent with this, explicit revokes
(`Service.RevokeSession`, `Service.RevokeSessionFamily`) now record their
event only when the store reports a real state change (no-op revokes of
terminal sessions record nothing).

## Rationale
The error registry and ADR-0012 are the normative contract; implementation
mappings must match them exactly so clients can rely on status, code,
retryable, and Retry-After semantics. Fail-closed behavior is preserved
everywhere: saturation and storage failures are retryable 503s, never
silent successes or misleading 401s.

## Consequences
- Clients retry 503 `overloaded` after 1s and 503 `database_unavailable`
  after 5s; 401/403 mappings are unchanged.
- Under rate-limiter saturation, evicted clients may receive a fresh bucket
  (documented trade-off for availability).
- The audit fixture's `rotation_family_reuse` event is now emitted in
  P1-003 through the recorder hook; durable emission remains P1-005 scope.

## Implementation notes (recorded at acceptance)
- Round-2 additional fixes folded into the same change: config validation
  rejects `auth.session.idleTimeoutSeconds < 60` (the fixed idle-refresh
  interval must not exceed the idle timeout); the throttle-skip validation
  path re-checks row state (TOCTOU guard parity with the write path);
  `deriveDummy` panics on an unparsable self-produced dummy PHC instead of
  silently skipping the derivation; the Idempotency-Key rejection runs after
  the per-IP bucket charge; out-of-bounds password verification is pinned to
  exactly one derivation by a counting-KDF test.
