# ADR 0068: P8-002 encrypted backup layer + P9-001 full conformance run (OPS-001, SEC-003, OPS-005, ARC-003)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P8-002 (encryption + retention + schedule primitives; the production scheduler wiring remains), P9-001 (full-run mechanism; the certification run itself is release activity)
- **Requirements:** OPS-001, SEC-003, OPS-005, ARC-003
- **Depends on:** P8-001/P8-003 (logical backup format + restore drills, ADR-0065), P7-003 (audit checkpoints, ADR-0063)

## Context

P8-002 requires scheduled encrypted local backups with retention, secret rotation support, and failure reporting. P9-001 requires running the complete dual-database conformance suite with a machine-readable summary. Both build on mechanisms delivered earlier (ADR-0065 backup format, the per-suite conformance runner).

## Decisions

### D-01 — Chunked AES-256-GCM encryption at rest (`internal/backup/encrypted.go`)

`EncryptCreate` takes a logical backup with `Create`, tars it, and encrypts the stream with chunked AES-256-GCM (1 MiB chunks, random 12-byte nonce per chunk) under a 32-byte key from a `KeyProvider` port (production: the secrets store). Chunking keeps memory bounded for large datasets and lets any chunk verify independently. The plaintext working directory is removed after encryption so no unencrypted copy remains. The outer plaintext manifest records the key IDENTITY (never key material), cipher suite, chunk count, plaintext and payload SHA-256 hashes, size, migration versions, and the latest audit checkpoint hash (ADR-0014: checkpoint hashes belong in encrypted backup manifests).

### D-02 — Verified decryption and restore

`DecryptRestore` verifies the payload SHA-256 before decrypting (tamper detection), authenticates every chunk (wrong key or tampering fails closed with an authentication error), verifies the plaintext SHA-256, extracts the tar with path-traversal rejection, and restores through the P8-001 `Restore` (FK-safe order, count verification, migration gate). Wrong-key and tampering tests prove nothing is restored on failure.

### D-03 — Retention and schedule primitives

`PruneEncrypted(dir, keep)` removes the oldest artifact sets by manifest CreatedAt, keeping the newest N (OPS-005 retention). `Schedule{Interval}.Due(lastRun, now)` gives exact boundary semantics (first run always due; due exactly at the interval) with an injectable clock for tests. The production scheduler wiring (ticker + failure reporting) remains.

### D-04 — Full conformance run mechanism (P9-001)

`cmd/conformance` gains a `-list` flag printing the registered suite names; `scripts/conformance/full.sh` runs every registered suite sequentially against both backends via the existing runner, retains per-suite summaries as evidence, and aggregates one `kind=conformance suite=full` envelope that passes only when every suite passes on both backends. Verified end-to-end: 66/66 suites pass (six SPA-driven suites initially failed only because the fresh sandbox lacked the web/e2e playwright npm dependency — an environment gap, not a code regression; all six pass once installed).

## Consequences

- Encrypted backup artifacts are portable, tamper-evident, and key-identity-only; key rotation means provisioning a new key ID and re-encrypting (old artifacts remain decryptable while the old key is retained, matching the audit key-rotation threat model).
- The full-run mechanism gives release certification a single command; the certification run itself (with the reference dataset) remains release activity.
- Secret rotation procedural support (P8-002 remainder) and the production scheduler remain.

## Verification

- `go test ./internal/backup/` — encrypted round-trip on both backends (no plaintext remainder, no key material in manifests, payload unreadable), wrong-key rejection, tamper detection, retention pruning, schedule boundaries.
- `make conformance SUITE=full` mechanism verified: 66/66 suites pass on both backends (after installing the web/e2e playwright dependency in the sandbox).
