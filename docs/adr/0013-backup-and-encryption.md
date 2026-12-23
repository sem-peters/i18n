# ADR 0013: Scheduled encrypted backups and credential-key rotation

- **Status:** Decided for the v1 operations baseline. Age v1.4.0 is **selected/approved for later encryption consumers, adoption pending and not currently in `go.mod`**. PostgreSQL 16.10 image/tools are verified locally only; backup implementation, packaging, and recovery drills are pending.
- **Date:** 2026-12-21
- **Requirements:** OPS-001, OPS-002, SEC-003, ARC-002; specification section 14 item 6

## Context

A local SQLite file or PostgreSQL volume is not a recoverable backup strategy. Reusable credentials and scheduled backups must remain encrypted even when the operator accepts an unencrypted database volume.

## Decision

### Schedule, retention, and artifacts

- Default schedule is cron `0 */6 * * *` in UTC: 00:00, 06:00, 12:00, and 18:00. The configured interval must not exceed 24 hours. This gives a nominal six-hour RPO, while acceptance still requires measured RPO ≤24 hours and RTO ≤4 hours.
- Keep the last **28 successful** backups by default (seven days at four per day), configurable from 1 through 400. A failed run never deletes the last good backup. Failed-run metadata is retained for seven days for alerting and does not count as a successful restore point.
- Default directory is `./data/backups`, mode 0700; artifacts and temporary files are mode 0600. The directory must be local filesystem storage in v1. Object storage and multi-node replication are outside v1.
- Compress with gzip using the Go standard library, then encrypt with `filippo.io/age` **v1.4.0 (selected/approved for later encryption consumers; adoption pending, not currently in `go.mod`)** using X25519 recipients. The encryption consumer must add the real import and run `go mod tidy`. Encryption is mandatory for scheduled backups; there is no plaintext scheduled-backup mode.
- The encrypted payload contains a versioned manifest with backup schema version, backend and version, application version, migration version, start/end timestamps, uncompressed payload SHA-256, table/resource counts, and revision high-water marks. Authentication/decryption and manifest hash verification precede restore.

### Backend-consistent capture

- **SQLite:** use `VACUUM INTO` to a protected temporary file on the same local filesystem, then stream gzip+age encryption. It produces a consistent copy while readers continue. Write blocking is measured and bounded; any driver-specific online-backup replacement requires equivalent consistency evidence and a short ADR.
- **PostgreSQL:** use `pg_dump --format=custom --no-owner --no-privileges` and `pg_restore` from **PostgreSQL 16.10**. The verified local reference is `postgres:16.10-bookworm@sha256:38471f330eb885e04de130b768d6db4e10469e2311879c7e5c699f6d2d8a1c74`; the disposable `i18n-phase0-postgres` service on port 15432 reported PostgreSQL, `pg_dump`, and `pg_restore` 16.10 and accepted connections. This replaces the earlier proposed 18.7 reference and verifies only the local image/tools. The client major must be at least the server major and the restore target must be compatible. The backup-enabled container image must contain the matching tools; a binary-only installation must document them as an operational prerequisite. Root packaging must make this explicit rather than assuming `pgx` includes `pg_dump`.
- Capture writes to a temporary name and atomically renames only after encryption, hash, and manifest verification succeed. Partial artifacts are removed and reported. Restore goes to a fresh database/node by default; overwriting an existing installation requires a separate explicit operator flow and pre-restore backup.

### Key separation and rotation

Use three independent keys:

1. **Backup recipient/identity:** the server receives only the age recipient public key for scheduled encryption. The operator holds the identity offline or in a protected recovery location.
2. **Credential-encryption recipient/identity:** reusable Google/OIDC credentials and other reusable secrets are age-encrypted before database storage. The server needs the corresponding identity at runtime, mounted as a non-symlink `0600` secret file. Secrets are never returned by API or included in logs/backups manifests.
3. **Audit HMAC key:** defined independently in ADR 0014; it must not reuse either age identity.

For backup-key rotation, configure the new recipient, run and restore-test a new backup, and retain the old identity until every backup requiring it has expired. For credential-key rotation, add the new recipient, re-encrypt every reusable secret transactionally, verify decryption with the new identity, then remove the old identity only after a restart/restore drill. Audit both procedures. Key IDs may appear in metadata; private identities and plaintext secrets may not.

An unencrypted database volume remains an explicit operator risk under SEC-003. Plaintext temporary capture files are short-lived, access-controlled, and removed after encryption; filesystem secure-deletion guarantees are not claimed. TLS 1.2+ remains required for HTTPS deployments.

### Restore procedure

1. Preflight a fresh node with compatible application, database, and migration versions and enough protected temporary storage.
2. Decrypt with the selected identity into a mode-0600 temporary location; verify age authentication, manifest schema, payload SHA-256, counts, and migration compatibility.
3. Restore using SQLite file replacement into a new data directory or `pg_restore` into a newly created database. Do not mix backend artifacts.
4. Run migrations only when the documented upgrade path requires them, then health checks and content/revision-count verification against the manifest.
5. Record start/end times, RPO/RTO, backend versions, hash/count evidence, and failures. Acceptance uses the full PERF-001 reference dataset, not a smoke database.

## Consequences

- PostgreSQL backup packaging has an explicit client-tool dependency; this is a cross-agent release integration point. Age is selected but not currently adopted in `go.mod`, and the verified 16.10 disposable service is not evidence of backup/restore, dual-architecture, Compose, or clean-node certification.
- Local encrypted backups protect artifacts but do not provide offsite disaster recovery or HA.
- Key rotation requires old-key retention until dependent artifacts expire.
- Nominal schedule intervals are not evidence of measured RPO/RTO.

## Verification required later

For both backends test online consistency, encryption inspection, wrong-key/tamper rejection, retention after failures, credential and backup-key rotation, interrupted capture, and timed fresh-node restore of the reference dataset. Publish actual RPO/RTO and do not mark OPS-001 complete from this ADR alone.
