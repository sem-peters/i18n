# ADR 0065: P8-001/P8-003 consistent logical backups and fresh-node restore drills (OPS-001, PERF-001, ARC-003)

- **Status:** Decided (implementing agent, 2026-12-25)
- **Date:** 2026-12-25
- **Tasks:** P8-001, P8-003 (drill mechanism; the 24h-RPO/4h-RTO certification against the full reference dataset remains P9 scope)
- **Requirements:** OPS-001, PERF-001, ARC-003
- **Depends on:** P1-002 (production migrations), P7-003 (audit checkpoints, ADR-0063 — backup manifests carry the latest checkpoint hash per ADR-0014)

## Context

OPS-001 requires consistent backend backups that produce restorable artifacts without stopping readers, and P8-003 requires proving fresh-node recovery. Physical backup mechanisms diverge per backend (SQLite online backup API vs PostgreSQL WAL/pg_dump) and would couple the project to driver- and tool-specific behavior; the project's ARC-003 rule requires every feature to run unchanged on both backends.

## Decisions

### D-01 — Backend-agnostic logical backup format (`internal/backup`)

`backup.Create` exports every production data table to `tables/<name>.jsonl` (one JSON object per row, column name → typed value; binary columns as `{"$bytes":"<base64>"}`) plus `manifest.json`, written LAST so an interrupted backup never leaves a manifest describing incomplete files. All source access is read-only SELECTs — readers are never stopped. The manifest records: schema version (`i18n-backup-manifest.v1`), creation time, backend, applied migration versions, per-table row counts, and the **latest audit checkpoint HMAC** (ADR-0014: the latest checkpoint hash belongs in backup manifests so operators can copy it to separate operational evidence).

### D-02 — Foreign-key-safe restore with verified counts

`backup.Restore` inserts data tables in a static foreign-key-safe order (parents before children, computed from the production DDL REFERENCES clauses and pinned against `migrations.ExpectedTables` by `TestRestoreOrderCoversCatalog`) inside ONE transaction, then verifies every table's live row count against the manifest. The target must already be migrated to at least the manifest's migration versions (verified; the history table itself is schema state, never restored). `sessions` — the only self-referencing table (`rotated_to_hash` points at the successor session) — is exported newest-first so every row's referent inserts before the row itself under immediate FK enforcement on both backends.

### D-03 — Same-backend restore only

Boolean columns are INTEGER-with-CHECK on SQLite and BOOLEAN on PostgreSQL, so a logical backup restores to the SAME backend type; `Restore` refuses a cross-backend restore with a clear error rather than silently mistranslating column types. (Cross-backend migration would need an explicit type-coercion layer and is not claimed here.)

### D-04 — Restore drills as dispatcher-native verification

`scripts/restore-drill/{sqlite,postgres}.sh` implement `make restore-drill BACKEND=<backend>`: seed a reference dataset exercising the identity/structure/translation/audit FK chains, back up, restore to a FRESH migrated node, and verify content, row counts, and the restored audit chain end-to-end (checkpoint included — `audit.Verify` passes on the restored database). The scripts emit the common verification envelope with kind `restore-drill` and exactly one matching backend leg, which the dispatcher validation requires. Drill wall times are logged as RTO evidence.

## Consequences

- Operators get a portable, inspectable backup artifact (plain JSONL + manifest) instead of opaque binary dumps; diffs and audits of backup content are possible with standard tools.
- P8-002 (scheduled encrypted backups) builds on this format: encryption and scheduling wrap `backup.Create`; the manifest's checkpoint hash flows into the encrypted backup manifest per ADR-0014.
- The 20-million-value reference dataset and the 24h-RPO/4h-RTO certification remain P9 scope; the drill mechanism and per-backend consistency proof are delivered here.

## Verification

- `go test ./internal/backup/` — catalog-coverage pin, full round-trip on SQLite and PostgreSQL (seed → backup → fresh-node restore → content + audit-chain verification), and the drill entry point.
- `make restore-drill BACKEND=sqlite` and `make restore-drill BACKEND=postgres` — both PASS through the dispatcher with valid passed envelopes.
