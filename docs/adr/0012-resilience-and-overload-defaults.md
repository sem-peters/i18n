# ADR 0012: Retry, rate, timeout, rotation, cache, and storage defaults

- **Status:** Decided for the v1 contract baseline; enforcement and benchmark-compatibility evidence are pending. **ADR 0020 supersedes only the sustained-load distribution mechanics; all rates, buckets, and PERF targets remain unchanged.**
- **Date:** 2026-12-21
- **Requirements:** SEC-004, AUTH-008, TR-007, TR-008, API-003, API-008, DOM-013, PERF-002; specification section 14 item 5

## Context

The specification delegates numerical resilience defaults but requires them to permit the reference load and to bound abuse, memory, temporary storage, and provider cost.

## Decision

The defaults, minimums, and units are in `docs/contract/defaults-v1.json`; the former retention `*MaxSeconds` fields are withdrawn and are not normative. The following explains their semantics; if prose and the machine file differ, the difference is a contract defect to resolve rather than silently choosing one.

### Provider retries

- Retry only network errors, HTTP 429, and 5xx. Permanent 4xx, output-validation failure, placeholder mismatch, cancellation, and revision conflict are not retried.
- Default maximum is **3 retries / 4 attempts total**. Initial backoff is 250 ms, multiplier 2, ceiling 4,000 ms, with full jitter: delay is random in `[0, min(ceiling, 250 * 2^retryIndex))` milliseconds.
- Honor `Retry-After` seconds or HTTP date by taking the later of the jittered delay and server-requested delay. A requested delay above 60,000 ms, or one that would exceed the 60,000 ms overall provider deadline, ends in final failure rather than an unbounded sleep.
- Each attempt has a 15,000 ms timeout; the overall attempt/retry sequence has a 60,000 ms deadline. Any final failure aborts the atomic apply. Already-made provider calls may remain billable.
- Intentional whole-job rerun requires a fresh ULID; retrying a provider response is not a new API-008 execution.

### Token buckets and concurrency

Buckets start full, refill continuously at the documented rate, hold fractional tokens, and charge one token per request. General and operation-specific buckets are independent and a request must pass every applicable bucket. If a bucket lacks tokens, return 429 `rate_limited`; `Retry-After` is `max(1, ceil(missingTokens / refillRatePerSecond))`. Concurrency saturation returns 503 `overloaded` with `Retry-After: 1` where appropriate.

Key defaults:

- Global HTTP and per-IP: 2,000 requests/s, burst 4,000 each.
- Per user/API-key subject: 100 requests/s, burst 200.
- Login: 30/min per IP (burst 10) and 10/min per account (burst 5); OIDC start: 60/min per IP (burst 20).
- Expensive exports: 100/s per subject (burst 200), 64 global concurrent exports.
- Writes: 10/s per subject (burst 20), 32 global concurrent large writes.
- Job starts: 30/min per subject (burst 10), 8 global background jobs, 2 per application, 4 concurrent provider calls per job.
- WebSockets: 10,000 global, 20 per subject, 256-message bounded send queue per connection; replay batches contain at most 1,000 events.

The PERF-002 runner must use ten API-key subjects, each offered 100 requests/s (95 canonical namespace reads, 4 metadata reads, 1 single-value write), and ten WebSocket connections per subject. This exactly fits the per-subject general bucket while remaining below the export bucket and global/per-IP headroom. A runner that exceeds a bucket must report the 429s and offered-load failure, not raise limits silently during measurement.

### Load-distribution supersession (ADR 0020)

The former 100-request block preserved 95/4/1 only overall: subjects 0–4 received only namespace reads, subjects 5–8 received 90% namespace reads plus 10% metadata, and subject 9 received 90% namespace reads plus 10% writes. Every write went to subject 9, so the per-subject requirement was not met.

ADR 0020 requires a **1,000-request superblock**: preserve `subject = globalRequestOrdinal % 10`, then use `subjectResidue = floor(globalRequestOrdinal / 10) % 100` to assign residues 0–94 to namespace reads, 95–98 to metadata reads, and 99 to a write. Every subject therefore receives 95/4/1 per superblock and per second, while the overall superblock contains 950/40/10. Operation-specific read/metadata/write ordinals continue to drive targets and no-repeat write mapping; actual coordinate/locale coverage is published separately.

Binding totals over 3,600 seconds are **3,600,000 requests; 3,420,000 namespace reads and 342,000 per subject; 144,000 metadata reads and 14,400 per subject; 36,000 writes and 3,600 per subject**. Confirmed inclusive global ordinal ranges are namespace **0..3,419,999**, metadata **0..143,999**, and writes **0..35,999**; each subject independently has **3,600 writes**. Earlier undercounted figures are withdrawn and must not be published.

### Timeouts and body/temp-storage bounds

- Read header 10 s; ordinary read body 30 s; ordinary handler 30 s; idle connection 120 s; graceful shutdown 30 s.
- Export handler 600 s; large apply handler 600 s; database query 10 s; ordinary transaction 30 s; large apply transaction 300 s; WebSocket write 15 s.
- Ordinary JSON body 1 MiB. Bulk upsert raw body limit 64 MiB, decoded canonical JSON limit 32 MiB, and 10,000 values, whichever limit is reached first. Each value remains at most 1 MiB of UTF-8.
- Exact replace and other large staged operations do not use the small-upsert limit. Snapshot temporary files are capped at 256 MiB each; large operations at 1 GiB each; aggregate temporary storage at 2 GiB. The performance acceptance requirement remains strictly below 1 GiB per large operation.
- Temporary directories are mode 0700 and files 0600. Stream to files, release database transactions before network streaming, and clean up on success, error, disconnect, and startup orphan collection.

Timeout responses use 504 `deadline_exceeded` or the appropriate 503 dependency/overload error. Limits return 413 with the registered specific code; unsupported encodings/media types return 415.

### API-key rotation and translation cache

- API-key rotation overlap defaults to **300 seconds**, configurable from 0 through 3,600 seconds. Old and new keys have the same currently effective grants during overlap. Scope changes and explicit revocation apply immediately to both; expiry of the overlap revokes the old key. Each newly generated secret is displayed only on its first response, never on API-008 replay.
- The persistent translation cache is **disabled by default**. When enabled, default TTL is 86,400 seconds (configurable 60–604,800), with at most 10,000 entries and 32 MiB per application and 512 MiB globally.
- Cache keys include application ID, provider, source locale, target locale, exact source bytes, placeholder-policy hash, and effective provider-configuration hash. Entries are never shared across applications by default. TTL expiry and explicit purge are audited where applicable; purge is an idempotent public mutation.

### Retention and ULID skew

Idempotency retention defaults to 400 days and job results to 30 days; both may be configured longer with **no approved maximum**. Their minimums are respectively 400 and 30 days, and configuration requires `idempotencySeconds >= jobResultSeconds` (equality is valid). Realtime replay defaults to 7 days (minimum 7, no approved maximum), and audit metadata to 400 days (minimum 400, no approved maximum). The former 3,650-day ceiling is withdrawn as unauthorized by OPS-005 and section 14; see ADR 0019. Receipt validity is fixed at 900 seconds. API-008 single-flight wait defaults to 30 seconds (configurable 5–120), summaries are capped at 4,096 bytes, and accepted future ULID skew is fixed at 300 seconds. See ADR 0011 for the exact `>=` boundary order.

## Consequences

- Defaults are explicit, testable configuration rather than scattered constants.
- The reference load fits only with its published subject/WebSocket distribution; changing that distribution requires revalidation.
- Strict body and temp limits can reject legitimate huge operations safely; streaming and staging are mandatory.
- Disabling the translation cache avoids cross-application content retention unless an operator opts in.
- No retention maximum may be enforced without a governing specification amendment. The API-contract owner must remove `idempotencyMaxSeconds`, `jobResultMaxSeconds`, `realtimeReplayMaxSeconds`, and `auditMaxSeconds` from `defaults-v1.json` and replace maximum-rejection fixtures with longer-than-former-ceiling acceptance cases.

## Verification required later

Test every bucket, refill/retry-header calculation, concurrency shed, timeout class, retry ceiling/jitter/`Retry-After`, rotation overlap and immediate revocation, cache key/TTL/purge/isolation, body/temp boundary, retention ordering, and ULID skew. Retain minimum and `idempotency >= job` rejection tests, but remove maximum-rejection tests and prove that a 4,000-day retention is accepted when ordering and minimums are valid. Run PERF-002 compatibility without modifying defaults and publish any failure as a blocker. Additionally prove `per_subject_mix_95_4_1`, `superblock_950_40_10`, `writes_not_confined_to_subject_9`, `write_ordinals_no_repeat_36000`, and separate actual coordinate/locale coverage under ADR 0020.
