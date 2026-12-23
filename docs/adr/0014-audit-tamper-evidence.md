# ADR 0014: Hash-chained, keyed audit tamper evidence

- **Status:** Decided for the v1 audit baseline; storage, verification, and tamper tests are pending.
- **Date:** 2026-12-21
- **Requirements:** OPS-004, OPS-005, SEC-003; specification section 14 item 7

## Context

Audit metadata must expose modification of sign-in, delegation, API-key, translation, copy, job, and administrative events. A plain hash chain can be recomputed by an attacker who can rewrite the database, so the mechanism needs a separate key and retention-safe checkpoints.

## Decision

### Append-only event chain

Each installation has one ordered audit sequence. Every event contains at least:

- `schemaVersion`, `kind: "audit-event"`, `sequence`, and `occurredAt`;
- actor type/stable ID, application-or-instance scope, action, request/correlation ID, and applicable idempotency ULID;
- relevant revision vector or content/structure revisions and bounded change counts;
- `previousEventHash`, audit `keyId`, and `eventHmac`.

For event `n`, compute:

```text
eventHmac[n] = HMAC-SHA-256(
  auditKey[keyId],
  "i18n-audit-v1\n" || raw32(previousEventHash[n]) || CJSONv1(event[n] without eventHmac)
)
```

Hashes use `hmac-sha256:` plus 64 lowercase hex characters. The genesis previous hash is 32 zero bytes. `sequence` is unique and monotonic; `previousEventHash` links to the immediately preceding retained event. The HMAC input domain separator, previous raw hash, and canonical event bytes are all mandatory.

The application database role has append/select permission but no update/delete permission on audit events. Where supported, add backend-enforced append-only triggers as defense in depth. Audit storage is separate from the bounded realtime feed. Large operations write one parent event with operation counts and optional bounded child samples, never millions of duplicate child records and never indefinite old/new translation values.

### Checkpoints and retention compaction

Write an HMAC-authenticated checkpoint every 86,400 seconds by default and before every audit-prefix compaction. A checkpoint contains `firstRetainedSequence`, `lastCompactedSequence`, `lastCompactedHash`, `previousCheckpointHash`, `createdAt`, `keyId`, and `checkpointHmac`. Its HMAC covers the canonical checkpoint without `checkpointHmac` and uses the domain separator `i18n-audit-checkpoint-v1\n`.

Audit retention defaults to 400 days and may only be extended within ADR 0012 limits. Compaction deletes only a verified prefix and first persists a checkpoint anchoring the new first retained event to the last compacted hash. Verification starts at the latest trusted checkpoint, recomputes every subsequent link/HMAC, and verifies checkpoint linkage. Deleting a middle record, changing a count/actor/scope/revision, reordering events, or truncating an uncheckpointed suffix is detectable.

The latest checkpoint hash is included in encrypted backup manifests and exposed through the protected audit-verification operation. Operators should copy checkpoint hashes to separate operational evidence where threat models require detection of combined database/key compromise.

### Key rotation and threat boundary

Each event/checkpoint carries a `keyId`. Rotation adds a new key, checkpoints the old chain, and signs a rotation link containing the old last hash and new initial hash. Old verification keys remain available until every record signed by them has expired. Plaintext keys are never stored beside the database; the runtime key comes from a protected secret file and reusable key material is encrypted at rest.

This mechanism is **tamper-evident, not tamper-proof**. An attacker with both database write access and every required HMAC key can rewrite history. Separate checkpoint copies, protected keys, append-only permissions, backups, and monitoring reduce that risk but do not eliminate it.

## Consequences

- Audit append participates in the same service transaction as the audited mutation whenever required by the operation.
- Retention compaction is more complex than deleting old rows; checkpoints are mandatory for correctness.
- Bulk audit volume remains bounded by parent events and counts.
- Verification needs controlled clock, canonical JSON, key-version, and crash-recovery tests on both backends.

## Verification required later

Test every required action class, actor/scope/revision/count accuracy, bulk parent size, append rollback, middle/prefix/suffix tampering, checkpoint verification, retention compaction, key rotation, and combined-threat limitations on SQLite and PostgreSQL. Do not claim OPS-004 completion without those results.
