# ADR-0071: P8-011 backup and upgrade failure injection with executed rollback

- Status: Decided (P8 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: OPS-001, OPS-002
- Supersedes: none
- Superseded by: none

## Context

P8-011 requires injecting backup and upgrade failures — interrupted backup,
failed preflight, failed migration, failed health check — and proving that
each preserves recovery evidence and follows the documented rollback policy
(ADR-0070). The P8-004 `upgrades` suite asserts that evidence is PRESERVED;
this suite additionally EXECUTES the recovery policy end to end.

## Decision

Add the `operations_failure_injection` conformance suite (five cases, both
backends) driving the production `internal/backup` and `internal/upgrade`
paths with real injected failures:

1. `interrupted_backup_leaves_no_usable_artifact` — a cancelled-context
   `backup.Create` fails; because the manifest is written LAST, the partial
   directory has no `manifest.json`, and `backup.Restore` refuses it even
   when a partial `tables/` payload is present. The source database is
   verified untouched.
2. `failed_backup_aborts_before_ddl` — an unwritable `BackupRoot` (a regular
   file) fails the pre-upgrade backup at the `backup` phase; the pending
   migration is NOT applied and the schema is unchanged.
3. `failed_preflight_then_successful_retry` — a cancelled-context run fails
   at `preflight` having written nothing; a retry on the same target then
   applies the pending migration (fix-and-re-run policy).
4. `failed_migration_resumes_after_fix` — a failing `BeforeMigration` hook
   fails the run at `migrate` with the pre-upgrade backup preserved and no
   partial DDL; re-running with the cause fixed resumes from recorded
   history and completes the upgrade with data intact.
5. `failed_health_check_rolls_back_via_backup_restore` — an injected failing
   health check fails the run at `health` AFTER the migration committed; the
   documented rollback is then EXECUTED: `backup.Restore` of the report's
   pre-upgrade backup into a fresh node recovers the pre-upgrade data
   (seeded row present, verified by the restore's own count checks) with
   none of the new schema.

The rollback target is a fresh node, matching the restore-drill path
(`make restore-drill BACKEND=<backend>`); docs/operations.md states this
explicitly.

## Consequences

- The rollback policy is no longer documentation-only: every phase's
  recovery path is continuously executed on both backends.
- The manifest-last backup invariant (interrupted backups are unusable, not
  silently restorable) is pinned by a conformance case.

## Evidence

- `make conformance SUITE=operations_failure_injection` — all 5 cases PASS
  on SQLite and PostgreSQL with a dispatcher-validated envelope.
- Complements `make conformance SUITE=upgrades` (ADR-0070) and both
  `make restore-drill` commands (ADR-0065).
