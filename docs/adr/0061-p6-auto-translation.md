# ADR 0061: P6-001..P6-010 auto-translation vertical slice (provider port, job runner, placeholder safety, bounded retries, dedup/cache, atomic apply, cancellation)

- **Status:** Decided (implementing agent, 2026-12-24)
- **Date:** 2026-12-24
- **Tasks:** P6-001..P6-010
- **Requirements:** TR-001..TR-009, API-008, AUTH-003, DOM-004, DOM-011, OPS-004, OPS-005, RT-003, SEC-003
- **Depends on:** P2-001 (authorization engine, ADR-0028), P2-005 (fail-closed scopes, ADR-0035), P2-006/P2-007 (translation storage/CRUD, ADR-0029/0030), P4-005 (outbox primitive, ADR-0050), P5-001 (change feed, ADR-0060)

## Context

Phase 6 implements the auto-translation vertical slice: Google as the sole v1 provider behind a port (TR-001), source selection rules (TR-002), target eligibility with authorization (TR-003/AUTH-003), direct idempotent job start (TR-004/API-008), persistent job state (TR-005/TR-009), bounded provider retries (TR-007), placeholder protection (TR-006), deduplication and optional cache (TR-008), staged bounded-memory atomic apply with bound-revision precondition rechecks (TR-005/DOM-011), and cancellation with post-commit publication (TR-009/RT-003).

## Decisions

### D-01 — Package architecture: port-adapter domain (`internal/autotranslate`)

The domain package defines ports — `Provider`, `EligibilityChecker`, `JobStore`, `TranslationCache`, `ApplyFunc`, `PublishFunc` — so the core logic (placeholder protection, deduplication, retry policy, cancellation state machine, job lifecycle) is storage-agnostic and runs unchanged on SQLite and PostgreSQL (ARC-003). The production adapter wires the real Google provider, the authorization-backed eligibility checker, the durable job store, and the set-based apply; tests inject fakes. This mirrors the codebase's existing port pattern (ADR-0002 module boundaries).

### D-02 — Placeholder protection: sentinel swap + multiset validation (TR-006)

Two complementary mechanisms:
- **ProtectTokens** replaces each placeholder match with an indexed sentinel (`__I18N_TOKEN_N__`) before the provider call, so providers that would mangle `{{name}}` or `%s` cannot corrupt them; **restore** swaps the sentinels back afterward.
- **ValidateTranslation** compares the sorted token multiset of source vs. restored translation. Word order may change; the multiset must be equivalent. Any mismatch aborts the job without database writes and identifies the key/locale (TR-006).

Default patterns: `{{name}}`, `${name}`, `%s`/`%d`/`%v`, `{0}`. Applications may configure custom patterns; the policy hash binds into the job's apply preconditions (TR-005).

### D-03 — Bounded retries: exponential backoff + jitter + Retry-After (TR-007)

`RetryPolicy{MaxAttempts: 4, BaseBackoff: 250ms, MaxBackoff: 8s, JitterFraction: 0.2}` (ADR-0012 defaults). Network/429/5xx errors retry; permanent 4xx returns immediately without retry. `Retry-After` response hints are honored. Any final failure aborts the apply (TR-005).

### D-04 — Deduplication and cache (TR-008)

In-job deduplication keys on SHA-256(targetLocale + NUL + sourceText) — exact pairs translate once. The optional application-scoped cache keys on (applicationSlug, provider, sourceLocale, targetLocale, textSHA256, placeholderPolicyHash), so cached content is never shared across applications by default and policy changes invalidate entries.

### D-05 — Job lifecycle and cancellation (TR-009)

States: `queued -> running -> applying -> succeeded|failed|canceled`. Pre-apply cancellation (`queued`/`running`) finalizes as `canceled` with no writes; apply-time cancellation (`applying`) returns `ErrCancellationRejected` (mapped to 409). Value events publish only after the single apply commit (RT-003), via the injected `PublishFunc`.

### D-06 — Bound-revision apply preconditions (TR-005, DOM-011)

Each job binds: per-namespace source/target content revisions, application structure revision, placeholder-policy hash, and effective provider-config hash (provider name + credential fingerprint — never the credential itself, SEC-003). The `ApplyFunc` port rechecks every bound value inside the apply transaction; any change aborts without writes.

### D-07 — Credential handling (TR-001, SEC-003)

Credentials flow through the `TranslateRequest.Credential` field and are never logged, returned, or persisted by the domain package. `CredentialFingerprint` produces a 16-hex-char SHA-256 prefix for binding and audit without reversible exposure.

## Alternatives considered

- **Embedding provider logic in the translations service**: rejected — the port-adapter split keeps the provider replaceable (TR-001 requires an interface) and the domain testable without network.
- **Row-by-row apply**: rejected — TR-005/DFF-006 require set-based staged writes in one transaction; the `ApplyFunc` port enforces this boundary.
- **Persisting credentials in job records**: rejected — SEC-003 requires encrypted, redacted secrets; only the fingerprint is bound.

## Verification

- `go test ./internal/autotranslate/...` — 16 unit tests covering placeholder safety, dedup, retries, cancellation, cache isolation, credential redaction.
- `make conformance SUITE=auto_translation` — 12 cases covering TR-001..TR-009 behaviors.
- `make phase-gate PHASE=6` — Phase 6 exit gate.
