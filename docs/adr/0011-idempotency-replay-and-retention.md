# ADR 0011: API-008 idempotency, replay, receipts, and retention

- **Status:** Decided for the v1 contract baseline; shared implementation and dual-database security/conformance tests are pending.
- **Date:** 2026-12-21
- **Requirements:** API-008, DFF-004, DFF-005, DFF-007, TR-007, OPS-005
- **Tasks/Evidence:** P0-003 contract authoring only; this task reference is not a specification requirement ID or acceptance-completion claim.

## Context

Retries must not duplicate writes, environment replacement, or billable provider work. At the same time, a mutation's own commit advances revisions and can make a naïve retry look stale. Secret-producing responses and expiring job results require special replay rules.

## Decision

### 1. Key syntax, subject, and uniqueness scope

`Idempotency-Key` is required on every non-exempt public mutation. It is one canonical uppercase ULID matching:

```regex
^[0-7][0-9A-HJKMNP-TV-Z]{25}$
```

Lowercase, non-Crockford characters, and other lengths are rejected with 400 `invalid_idempotency_key`; equivalents are never normalized. Decode the 48-bit integer Unix-millisecond timestamp from the first ten characters.

The durable uniqueness key is exactly:

```text
(subject, operation, application_scope, idempotency_key)
```

- `subject` is `user:<stable-user-id>` or `api-key:<stable-key-id>`, never a password, token, or key secret. API-key rotation creates a new subject; the old subject's records do not authorize the new key.
- `operation` is the exact OpenAPI `operationId` from ADR 0010.
- `application_scope` is `application:<application-slug>` or the literal `instance`. The structured prefix prevents collision with an application named `instance`.

The same ULID may therefore be used independently by two subjects, two operations, or two applications. A route cannot choose a broader scope to avoid a conflict. Instance administrators still have a user subject; their role does not merge records across users.

### 2. Canonical request-payload hash

After route decoding, authentication, canonical syntax/schema validation, and before any domain staleness check, construct this CJSONv1 envelope:

```json
{
  "schemaVersion": 1,
  "kind": "idempotency-request",
  "hashAlgorithm": "cjson-v1-sha256",
  "operation": "applyExactReplace",
  "applicationScope": "application:acme",
  "target": {
    "method": "POST",
    "route": "/v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply",
    "path": {"applicationSlug": "acme", "environmentSlug": "prod"},
    "query": {}
  },
  "body": {
    "mediaType": "application/vnd.i18n.canonical+json",
    "schemaVersion": 1,
    "payloadSha256": "sha256:<body digest>"
  }
}
```

`payloadHash` is `sha256:` plus SHA-256 hex over the CJSONv1 envelope. Rules:

- `target.path` contains decoded parameter values, so alternate valid percent-encodings do not change the hash. `target.route` is the matched OpenAPI template, not a client-supplied string.
- `target.query` maps each lowerCamelCase query name to an array of exact string values. Arrays are sorted ascending and duplicate values retained. Repeated singleton parameters are rejected. Target and filters are therefore hashed even when the body is empty.
- JSON `body.payloadSha256` hashes the CJSONv1 body. NDJSON uses the length-prefixed record algorithm in ADR 0009 and additionally records `recordCount`. Body `schemaVersion` and normalized base media type are included; header whitespace/order is not.
- A no-body mutation uses `mediaType: "none"` and the SHA-256 of the empty byte string, with no body `schemaVersion` or `recordCount`.
- Request `Content-Encoding` must be identity for mutations in v1. Authorization, cookies, `Idempotency-Key`, User-Agent, request IDs, and transport framing are not payload data and are excluded. Mutation responses have a fixed canonical replay envelope, so content negotiation does not alter execution semantics.
- Copy and exact-replace apply carry the opaque token in `X-I18N-Receipt`. The optional top-level envelope property `receipt` contains that exact token and is required for those operations, so changing receipts changes the payload hash. Preview omits it. Preview and apply use the same canonical desired-state body for exact replace; `desiredPayloadHash` is the body hash, while API-008 hashes the envelope including operation and receipt.
- **HELD:** generic deletion apply and its optional envelope property `confirmation` are not active implementation inputs. Any future `c1_` token, impact hash, or revision/incarnation binding requires an ADR 0019-approved revision-domain key table and plan phase/DEP placement; ADR 0017 is non-normative background. Existing P2-007 environment-local delete is preserved. Completed lookup ordering for active idempotency records is unchanged.
- Subject is represented in the uniqueness scope rather than duplicated in this envelope. Operation and application scope appear in both places as defense in depth.

Large request bodies are hashed while streaming to bounded temporary storage. Neither the canonical envelope nor the idempotency record retains the large body.

### 3. Processing order and single-flight

The normative order is:

1. Enforce transport mode, body/temporary-storage limits, authentication, route/scope resolution, and current scope authorization. Direct mixed-scope requests fail closed. Do not perform receipt-expiry, revision-staleness, or eligibility checks yet.
2. Validate ULID syntax and clock skew, parse and schema-validate the canonical request, and compute its payload hash. Malformed or unknown-field input is rejected before idempotency lookup.
3. Compute `idempotencyExpiryMs = ulidTimestampMs + currentIdempotencyRetentionSeconds * 1000`. If `nowMs >= idempotencyExpiryMs`, return 410 `idempotency_key_expired` and execute nothing. This applies even if cleanup already removed the record and takes precedence over mismatch, job-result expiry, and receipt/revision checks.
4. Look up the exact scoped record atomically.
   - Different stored payload hash: return 409 `idempotency_payload_mismatch`; never execute.
   - Same hash and `completed`: replay now, before receipt, revision, or eligibility staleness checks.
   - Same hash and `running`: join the single-flight wait; do not start another execution.
   - No record: insert a durable `running` record with the scoped unique key. If a concurrent insert wins, re-read and follow the matching/mismatch rules above.
5. Only a first-time execution performs domain receipt, revision, eligibility, and permission revalidation inside the required transaction. Persist the completed status and bounded non-secret summary atomically with a database mutation. Release all same-flight waiters only after that outcome is durable.
6. First execution returns `Idempotency-Replayed: false`. Completed/waiting replay returns the original HTTP status, `Idempotency-Replayed: true`, `Idempotency-Payload-Hash`, and the versioned `idempotent-replay` summary.

Current authentication and scope authorization always precede replay, so revocation prevents access to a prior result. Resource existence, old receipt validity, old expected revisions, and old eligibility are domain stale checks and occur only for first-time execution after step 4.

The default single-flight wait is 30 seconds. A waiter still blocked then receives 503 `idempotency_wait_timeout` with `Retry-After: 1`; its retry joins or replays the same record. In-memory waiters are only an optimization—the database unique record is authoritative.

A crashed or uncertain `running` operation is never automatically re-executed. Recovery first reconciles the durable transaction/job outcome. Until then, retry receives 503 `idempotency_recovery_required`. This intentionally favors at-most-once execution over blind exactly-once claims. Provider jobs persist their job ID before provider calls so a valid same-key retry recovers that job rather than starting billable work again. ADR 0019 defines the normative `running`, `completed`, `recovery_required`, and `aborted` state machine and prohibits an automatic return to `running`.

### 4. Completed outcomes and non-secret replay

Once step 4 selects first-time execution, record the final known outcome, including a domain 409 or a known technical failure, so a retry does not repeat it. A successful database mutation commits its completed outcome in the same transaction. A rolled-back domain outcome first rolls back all content/outbox changes and then persists the failure outcome in an idempotency-only transaction; it must never record success for uncommitted content. Authentication, malformed-input, and overload rejections before a record is created are not execution outcomes. If the outcome cannot be persisted, the operation remains `running/uncertain` and follows recovery rather than automatic re-execution.

The replay body conforms to `idempotent-replay-v1.schema.json` and contains the original status, operation, bounded summary, record timestamps/hash, and `resultExpired`. HTTP status remains the original status; `originalStatus` in the body supports stable CLI NDJSON logs.

- Summaries are at most 4096 canonical bytes and use only the closed summary fields: resource type/ID/state, change counts, revision vector, job ID/state, receipt metadata, and secret/receipt-redaction markers.
- Never store or replay large request/response payloads, translation values, provider credentials, reusable API-key secrets, session tokens, recovery links, or raw preview-receipt capabilities.
- A secret-producing first response may contain the secret once under its endpoint-specific schema. Every replay omits it and sets `summary.secretRedacted: true`. Rotation and recovery responses follow the same rule. A first preview may return its raw `r1_` receipt once; replay omits the token and sets `summary.receiptRedacted: true`, requiring a fresh preview if the client lost it.
- A 409 mismatch and 410 expiry are new structured errors, not replay envelopes. They never include the stored canonical request or secret summary.

### 5. Retention and exact boundary state machine

Defaults and minimums are machine-readable in `docs/contract/defaults-v1.json`. No maximum retention is approved; the API-contract owner must remove the former maximum fields and maximum-rejection fixtures:

| Data | Default | Rule |
|---|---:|---|
| Idempotency metadata and bounded summaries | 400 days = 34,560,000 s | Configurable longer; expiry uses ULID timestamp |
| Job status and full results | 30 days = 2,592,000 s | Configurable longer; may not exceed idempotency retention |
| Diff/exact-replace receipt validity | 15 minutes = 900 s | Fixed, never extended by record retention |
| Realtime replay feed | 7 days = 604,800 s | Longer configurable; compaction forces snapshot resync |
| Operation audit metadata | 400 days = 34,560,000 s | Longer configurable; hash-chain checkpoints preserve verification |

A day is exactly 86,400 seconds. Valid configuration requires `idempotencySeconds >= jobResultSeconds`; equality is valid, and a smaller idempotency value is rejected at startup. The documented minimums remain 400 days for idempotency metadata and 30 days for job results. **No maximum is enforced**: the former 3,650-day ceiling was unauthorized and is withdrawn by ADR 0019.

For a job started by an idempotent request:

```text
I = ulidTimestampMs + idempotencySeconds * 1000
J = jobCreatedAtMs + jobResultSeconds * 1000
R = receiptIssuedAtMs + 900 * 1000
```

At each same-key retry, evaluate in this exact order:

1. **`nowMs >= I`:** return 410 `idempotency_key_expired`; no write, provider call, or job recovery execution. This wins when `I == J`, when both boundaries have passed, and when the record was already compacted.
2. **Otherwise, `nowMs >= J` for a matching completed job operation:** return the original HTTP status and original job ID/last durable state with `resultExpired: true`, omit full results, and make no provider calls.
3. **Otherwise, matching completed record:** replay its original status and bounded summary with `resultExpired: false`.
4. **Otherwise, first-time execution:** apply domain checks. For a receipt, `nowMs >= R` returns 409 `receipt_expired`; other stale bindings return the appropriate 409. A completed matching retry never reaches this branch merely because its own commit advanced a revision or because its receipt later expired.

`J` starts at durable job creation, while `I` starts at the ULID timestamp. Equal configured durations do not guarantee equal instants if creation is later; implementations must compare the actual instants. When the instants are equal, branch 1 explicitly wins. Full job results may be purged at `J`, while the bounded API-008 job ID/state summary remains until `I`.

Receipt metadata may remain stored for 400 days, but that retention never extends `R`. A new ULID presenting an old receipt after 15 minutes receives 409 even if its audit/idempotency metadata remains. An intentional whole-job rerun or new apply requires a fresh explicit request and fresh ULID.

Cleanup may delete records at or after their applicable expiry. An unknown but timestamp-expired ULID still receives 410 from branch 1; cleanup must never make it executable again. Expiry uses wall-clock Unix milliseconds and `>=`; single-flight waits use a monotonic clock. Future ULIDs more than 300 seconds ahead are rejected with 400 `idempotency_clock_skew`; future skew up to 300 seconds is accepted. Past timestamps are not rejected as “skew”—normal expiry rules apply.

### 6. Own-commit and stale-retry examples

- An exact replace commits target revision 42→43 and its completed record in one transaction. The same key/payload retry looks up that completed record before comparing expected revision 42 and replays the original result without another write or outbox event.
- The same retry after the receipt's 15-minute validity but before idempotency expiry still replays. A fresh ULID with that receipt receives 409 `receipt_expired`.
- The same key with a changed desired payload receives 409 even if the original apply is complete. After idempotency expiry, the 410 branch takes precedence and nothing executes.
- A translation-job retry after 30 days but before 400 days returns the original job ID/state and `resultExpired: true`, with a fake-provider call count unchanged. At 400 days it returns 410, also with no provider call.

Normative executable models and goldens are under `docs/contract/fixtures/idempotency/` and `docs/contract/fixtures/exact-replace/`.

## Consequences

- Clients must persist the ULID with the exact canonical request until the outcome is known.
- Services need transactional outbox/idempotency integration and explicit crash recovery, not just a middleware cache.
- Retention compaction and clock control are security-sensitive behavior.
- Replay summarizes rather than reproducing large or secret original bodies.

## Verification required later

Run concurrent single-flight, scope isolation, mismatch, own-commit, secret-replay, crash/recovery, default/configured/equal/invalid retention, exact-boundary, clock-skew, cleanup/no-reexecution, fixed-receipt, and fake-provider no-call tests on both databases. The standalone fixture model is supplementary and does not mark API-008 implemented or complete.
