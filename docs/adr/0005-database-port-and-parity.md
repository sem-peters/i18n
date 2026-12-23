# ADR 0005: Database port and dual-backend parity

- **Status:** Decided for the v1 contract baseline; adapters and conformance harness are pending.
- **Date:** 2026-12-21
- **Requirements:** ARC-002, ARC-003, DOM-011, API-003, DFF-005, RT-003

## Context

SQLite and PostgreSQL differ in locking, identity generation, upsert syntax, transaction behavior, and online backup. Leaking those differences into services would create product-semantic drift.

## Decision

Define consumer-owned storage ports for applications/structure, translations and revisions, idempotency, diff staging/receipts, jobs, audit, outbox/replay, backup, and migrations. Services depend on the ports, never on SQL dialects.

### Port contract

1. Methods accept `context.Context`, explicit tenant/application scope, expected revisions where applicable, and a unit-of-work/transaction handle. They return domain results or typed sentinel errors; no adapter-specific error escapes.
2. A unit of work exposes atomic commit/rollback and the ability to append content changes, idempotency outcomes, audit records, and outbox events in the same transaction.
3. Snapshot export returns a revision vector plus an immutable staging handle. The read transaction closes before network streaming.
4. Large copy, exact replace, and translation apply use set-based staging/apply methods with bounded streaming. Row-by-row ORM-style writes are prohibited.
5. Optimistic concurrency uses explicit expected value/content/structure revisions. The adapter translates lock/unique/revision failures into the same typed conflicts on both backends.
6. ULIDs and revision values are generated or allocated according to one domain algorithm; database auto-increment values are not exposed as public revisions.
7. Backup, restore verification, migration, compaction, and health methods are part of the operational port so acceptance procedures can run unchanged except for documented backend-specific commands.

### Transaction and locking rules

- SQLite uses WAL for normal operation, one writer, `busy_timeout`, and bounded retries only for recognized lock/busy errors. A transaction that needs a consistent snapshot plus write upgrades at a documented point; it must not assume PostgreSQL MVCC behavior.
- PostgreSQL uses explicit isolation for revision-checked writes and snapshot exports. `SELECT ... FOR UPDATE` or equivalent revision predicates are encapsulated in the adapter.
- Both adapters enforce the same unique scopes, including `(subject, operation, application_scope, idempotency_key)` and per-application realtime sequence.
- No backend may silently narrow authorization, omit missing values, normalize text, or return a different error category.
- Backend-specific SQL stays in its adapter and is covered by the same behavioral suite.

## Consequences

- Some queries will be less concise than a single dialect-specific implementation.
- The port must expose staging and lock-time metrics needed by DFF-006/TR-005 rather than hiding them.
- Full parity is an acceptance obligation, not an assumption based on using `database/sql`.

## Verification required later

Run the unchanged conformance suite against isolated SQLite and PostgreSQL databases, including migration, rollback, concurrent revision checks, idempotency single-flight/recovery, snapshot consistency, backup/restore, compaction, and failure injection. Record any unavoidable operational command difference in the benchmark/operations guide without changing product semantics.
