# ADR-0070: P8-004 controlled upgrades with phase-tagged evidence

- Status: Decided (P8 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: OPS-002 (with OPS-001 backup evidence)
- Supersedes: none
- Superseded by: none

## Context

P8-004 requires controlled upgrades: preflight, pre-upgrade backup,
transactional migrations where supported, post-health checks, and documented
downgrade restrictions, verified by `make conformance SUITE=upgrades` with
failure injection. The repository already provided the primitives —
`migrations.Preflight` (backend identity), `migrations.CheckStatus`
(applied/pending/unknown comparison), the atomic `contract.Migrator` (each
migration + history row commits atomically on both backends), and
`internal/backup` logical backups — but no single ordered, evidence-producing
upgrade path.

## Decision

Add `internal/upgrade` with `Run(ctx, db, backend, Config) (Report, error)`
executing five ordered phases, each failure tagged with its phase via
`*upgrade.Error{Stage, Err}` (`preflight`, `status`, `backup`, `migrate`,
`health`):

1. **Preflight** — `migrations.Preflight`; stops before any write.
2. **Status** — new `migrations.CheckStatusFor` (CheckStatus refactored to
   delegate to it) evaluates the EFFECTIVE migration list, so injected or
   extended lists get identical semantics. Unknown applied versions refuse
   the downgrade (`ErrDowngradeRestricted`); nothing pending is a no-op that
   writes nothing.
3. **Pre-upgrade backup** — required (Config.BackupRoot) whenever the target
   has an applied schema and the upgrade would change it; taken BEFORE any
   DDL via `backup.Create` into `<root>/pre-upgrade-<timestamp>`; a fresh
   database skips it with a recorded reason.
4. **Migrate** — the effective migrator (production by default;
   `Config.Migrator` injects extended lists and failing hooks for
   failure-injection evidence) applies pending migrations with the existing
   atomic per-migration commits.
5. **Post-health** — status must be current; configured `HealthCheck`s must
   pass (production default: all expected tables present).

The returned `Report` always carries the evidence gathered before a failure
(backup directory + manifest, status before/after, per-check health results).
Rollback policy (documented in docs/operations.md): preflight/status/backup
failures wrote nothing; migrate failures need no data rollback (atomic
commits) — fix and re-run; health failures happen after DDL committed and are
rolled back by restoring the report's pre-upgrade backup. Downgrades are
restricted: the only supported path is restoring a backup taken with the older
schema; both readiness and `upgrade.Run` refuse them.

## Consequences

- One auditable upgrade entry point with phase-tagged errors and preserved
  evidence, instead of ad-hoc migrate invocations.
- Failure injection at every phase is first-class (cancelled-context
  preflight, missing BackupRoot, failing migration hook, failing health
  check) and continuously verified on both backends.
- `Config.Migrator`/`HealthChecks` are explicitly test/failure-injection
  surfaces; production callers pass a zero Config plus BackupRoot.

## Evidence

- 8 unit tests in `internal/upgrade` (fresh, no-op, backup-with-data,
  downgrade refusal, failed preflight, backup-required, failed migration,
  failed health) pass on SQLite and PostgreSQL.
- `make conformance SUITE=upgrades` (7 cases: fresh_database_upgrade,
  noop_upgrade_on_current, pre_upgrade_backup_existing_data,
  downgrade_refused, failed_preflight_preserves_state,
  failed_migration_preserves_evidence, failed_health_check_preserves_evidence)
  passes on both backends with a dispatcher-validated envelope.
- Existing `internal/migrations` tests pass unchanged after the
  CheckStatusFor refactor.
