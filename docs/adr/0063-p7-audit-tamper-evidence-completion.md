# ADR 0063: P7-003 tamper-evident audit completion — checkpoints, verified-prefix compaction, key rotation (OPS-004, OPS-005, SEC-003)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P7-003
- **Requirements:** OPS-004, OPS-005, SEC-003
- **Depends on:** P1-005/P2-012 (audit appender and mutation auditing, ADR-0014/0019/0037), P7-005 (retention configuration, ADR-0062)

## Context

ADR-0014 selected a hash-chained, keyed tamper-evidence mechanism and deferred its retention-safe completion: the early appender (P1-005) and operation-level auditing (P2-012) deliberately did not implement checkpoint writing, retention compaction, or key rotation. P7-003 owns that completion. ADR-0014 mandates: an HMAC-authenticated checkpoint every 86,400 seconds by default and before every audit-prefix compaction; compaction that deletes only a verified prefix after first persisting a checkpoint anchoring the new first retained event to the last compacted hash; verification that starts at the latest trusted checkpoint; and key rotation that checkpoints the old chain and signs a rotation link containing the old last hash and new initial hash.

## Decisions

### D-01 — Checkpoint format and HMAC (`internal/audit/checkpoint.go`)

A checkpoint row carries `sequence` (checkpoint series number from 1), `firstRetainedSequence`, `lastCompactedSequence`, `lastCompactedHash`, `previousCheckpointHash`, `createdAt`, `keyId`, and `checkpointHmac`. The HMAC input is `HMAC-SHA-256(key, "i18n-audit-checkpoint-v1\n" || CJSONv1(checkpoint without checkpointHmac))` — unlike the event HMAC, no separate raw32 previous-hash term is prepended because `previousCheckpointHash` is a canonical field inside the document. Sequences are decimal strings in the canonical input per ADR-0009. `Appender.WriteCheckpoint` anchors the current retention state (first retained = `MIN(sequence)`, compaction high-water marks carried from the latest checkpoint) and links `previousCheckpointHash` to the preceding checkpoint's HMAC (genesis = 32 zero bytes for the first).

### D-02 — Checkpoint-aware verification (`internal/audit/verify.go`)

`Verify` now verifies the checkpoint chain first — every checkpoint HMAC must recompute under its stored `keyId` and each `previousCheckpointHash` must link to the preceding checkpoint — then anchors the event scan at the latest checkpoint: `expectedSequence = firstRetainedSequence`, `previousHash = lastCompactedHash`. With no checkpoints the scan starts at the genesis hash exactly as before (backward compatible). Deleting a middle record or the first retained event presents a sequence gap against the anchor and fails with `ErrChainBroken`; any content tampering fails HMAC recomputation. `VerifyResult` gains `CheckpointsVerified`.

### D-03 — Verified-prefix compaction

`CompactPrefix(ctx, db, backend, keySource, upToSequence)` first runs full chain verification and refuses to delete anything from an unverified chain. It then writes the anchoring checkpoint (`firstRetainedSequence = upToSequence+1`, `lastCompactedSequence = upToSequence`, `lastCompactedHash` = the event HMAC at `upToSequence`) and deletes events `<= upToSequence` in ONE transaction, so a crash never leaves a deleted prefix without its anchor. Compaction below the carried high-water mark is rejected. Appends continue from the retained head.

### D-04 — Key rotation with a signed rotation link

`Appender.RotateKey(ctx, newKeyID)` runs in one transaction: (1) checkpoint the old chain under the old key; (2) retire the old `audit_keys` row (`state='retired'`, `retired_at` set) BEFORE inserting the new active row, because `AppendTx` resolves the single active key; (3) append the rotation-link event (`action = "audit.key.rotated"`, instance scope, system actor, `changeCounts` carrying old/new key IDs). AppendTx links its `previousEventHash` to the old chain head and signs it under the new key, so the link is exactly the ADR-0014 signed old-last-hash → new-initial-hash binding. Old key material must remain available from the `KeyMaterialSource` until every record signed by the old key has expired; verification of the multi-key chain reads each key once (per-key material cache).

### D-05 — Threat boundary pinned by tests

The mechanism is tamper-evident, not tamper-proof (ADR-0014). Tail truncation leaves a shorter internally valid chain that `Verify` alone cannot detect; detection requires comparing the verified head hash against separately held operational evidence (encrypted backup manifests, copied checkpoint hashes). Unit tests pin this boundary explicitly rather than claiming detection `Verify` does not provide. All chain-mutating operations serialize on the active-key row lock (PostgreSQL `FOR UPDATE`; SQLite database-level writer serialization), and key material is warmed outside transactions per the P2-013 R3 pool-deadlock constraint.

## Consequences

- Retention compaction of audit events is now safe to schedule: it is gated on full verification and atomic with its anchor checkpoint.
- The periodic checkpoint scheduler (every 86,400 seconds by default) belongs to the background-jobs wiring; the `WriteCheckpoint` primitive and `DefaultCheckpointInterval` constant are provided here.
- Backup manifests must include the latest checkpoint hash (ADR-0014); the P8-001 backup implementation consumes `LatestCheckpoint`.
- Key rotation is operator-invoked through `RotateKey`; the composition root must provision successor key material under `audit.KeySecretName(newKeyID)` before rotation, matching the production secrets-store wiring.

## Verification

- `go test ./internal/audit/` — 9 new unit tests (checkpoint anchoring, checkpoint tampering, compaction anchor/delete/continue, compaction refusal, retained-prefix deletion, tail-truncation boundary, rotation link, old-segment tampering, invalid rotation IDs) on SQLite and PostgreSQL.
- `make conformance SUITE=audit_integrity` — 7 cases on both backends (wrapper `scripts/conformance/audit_integrity.sh`, registered in `SuiteManifest`).
