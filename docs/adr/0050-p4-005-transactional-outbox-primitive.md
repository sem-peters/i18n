# ADR 0050: P4-005 generic transactional outbox primitive

- **Status:** accepted
- **Date:** 2026-12-23
- **Task:** P4-005 (REQ RT-003; failure-injection evidence style shared with DFF-005)
- **Depends on:** P0-007 (deterministic test doubles: manual clock, crash points, transaction failure injection)

## Context

RT-003 requires a transactional outbox: "Insert ordered change-feed events in
the same database transaction as the content change… Reconnect replay reads
the durable feed… crash and failure-injection tests find neither uncommitted
events nor committed changes without replay records." P4-005 delivers the
GENERIC primitive only — the done-when explicitly forbids embedding
copy-planning or `environment-replaced` policy in it. Per-feature emission
(atomic copy P4-006, exact replace P4-007, the generalized change feed
P5-001), post-commit hub wakeup and relay (P5-003), and retention compaction
(OPS-005) are separately owned and are NOT claimed here.

Three existing decisions constrain the design:

1. **DOM-011** requires "a monotonic per-application sequence for realtime
   replay", and the production schema already carries
   `application_revisions.realtime_sequence` with a domain allocator
   (`AdvanceRealtimeSequence`, which "only persists and allocates" — event
   publication driving it belongs to P5-001).
2. **ADR-0017 section 7.1** defines the `realtime_sequence_domain` as
   `(application_slug)` with the per-application high-water mark and requires:
   "Allocation must be atomic in the same transaction as the mutation, using
   a unique-domain-key update/insert that increments and returns the
   high-water value… A read-then-write allocator outside the transaction is
   prohibited. Concurrent allocation tests must prove uniqueness and
   monotonicity."
3. **ADR-0017 section 7.2** places revision-domain rows "outside resource
   cascades and all compaction… No compaction job may delete them."

The established appender pattern is `internal/audit`'s `Appender`
(`AppendTx` inside the caller's transaction, driver-neutral SQL through
`internal/storage/contract`, backend branching only where semantics demand
it).

## Decision

### New package `internal/outbox` (driver-neutral, policy-free)

The primitive lives in a new package `internal/outbox` depending only on the
standard library and `internal/storage/contract` — the same dependency shape
as `internal/audit`'s appender (ADR-0002). It imports no concrete adapter, no
driver, and no domain or service package. The architecture test
(`TestProhibitedEdge_OutboxPrimitiveGenericity`) pins this structurally: the
only allowed in-module dependency is the storage contract, so no feature
package — present or future — can leak copy-planning or
`environment-replaced` policy into the primitive through an import without an
explicit, reviewable rule change.

### Schema: production migration 0016 (`outbox.sql`, both backends)

- **`outbox_streams`** — the generic per-stream high-water mark
  (`stream_id` TEXT PRIMARY KEY, `last_sequence` BIGINT NOT NULL). This is
  ADR-0017's `realtime_sequence_domain` with a caller-defined stream key: in
  the realtime use case the stream is the application, but the primitive
  itself knows no application concept. Rows are created lazily by the
  appender inside the caller's transaction on a stream's first append; the
  migration seeds nothing (every production table except
  `schema_migrations` starts empty, asserted by
  `TestProhibitedShellRowCatalog`).
- **`outbox_events`** — the durable replay records (`stream_id`, `sequence`,
  `event_type`, `occurred_at` TEXT RFC3339Nano UTC, `payload` TEXT), PRIMARY
  KEY `(stream_id, sequence)`. The composite primary key enforces per-stream
  sequence uniqueness and serves the ordered replay read
  (`stream_id = ? AND sequence > ? ORDER BY sequence`) as a pure index
  condition on both backends. There is deliberately **no foreign key** to
  `outbox_streams` and no cascade: outbox rows stay outside every resource
  cascade and every compaction (ADR-0017 section 7.2), and the primitive must
  not depend on any feature's resource lifecycle.

### Per-stream sequence allocation, atomic in the caller's transaction

`Appender.AppendTx(ctx, tx, event)` runs entirely on the caller's `*sql.Tx`:

1. `INSERT INTO outbox_streams (stream_id, last_sequence) VALUES (?, 0) ON
   CONFLICT (stream_id) DO NOTHING` — lazy, idempotent stream-row creation
   (deterministic primary key; concurrent first appenders converge on one
   row).
2. `UPDATE outbox_streams SET last_sequence = last_sequence + 1 WHERE
   stream_id = ?` — the atomic increment. On PostgreSQL the UPDATE holds the
   stream row lock until the transaction ends, serializing concurrent
   same-stream appenders; on SQLite the adapter's immediate transaction lock
   serializes writers database-wide.
3. `SELECT last_sequence FROM outbox_streams WHERE stream_id = ?` — reads
   this transaction's own increment (the row lock from step 2 prevents any
   interleave).
4. `INSERT INTO outbox_events …` with the allocated sequence.

Consequences, all proven on both backends by unit tests and the
`outbox_primitive` conformance suite:

- The event row, the high-water increment, and the caller's mutation commit
  or roll back **together** (RT-003): a rolled-back fixture leaves no event,
  no stream row, and no consumed sequence — committed sequences stay unique,
  monotonic, and gap-free per stream.
- Concurrent same-stream appenders never receive the same sequence
  (ADR-0017 section 7.1 uniqueness/monotonicity); different streams do not
  block each other on PostgreSQL.
- No pool reads inside `AppendTx`, so the pool-deadlock class
  `internal/audit` documents for key-material resolution cannot occur here,
  even at `MaxOpenConns(1)`.
- Callers must keep the surrounding transaction short and deadline-bounded —
  the stream row lock is held until commit/rollback (same constraint
  `internal/audit` documents for its `AppendTx`).

### API surface

- `Appender.AppendTx(ctx, tx, event) (int64, error)` — the primary path:
  append inside the caller's transaction, returning the assigned per-stream
  sequence. `Appender.Append(ctx, event)` is the fire-and-forget own-
  transaction convenience (events that need no atomic coupling).
- `Reader.ReadStream(ctx, streamID, afterSequence, limit)` — ordered replay
  from a position, page-bounded by `MaxPageSize = 1000` (RT-002's bounded
  change feed); callers page with the last returned sequence.
- `Reader.LatestSequence(ctx, streamID)` — the durable high-water mark (0 for
  a never-appended stream), for relay/polling recovery (P5-003).
- `Event{StreamID, Type, Payload, OccurredAt}` / `Record{…}` — stream
  identity, event type, and payload are **caller-defined and opaque**: no
  type constants, no closed sets, no payload parsing. `OccurredAt` is stamped
  from the injected clock when zero. Validation rejects only empty
  stream/type, negative positions, and out-of-range limits.

### Alternatives considered and rejected

- **Global sequence counter** (single `outbox_state` row): rejected — it
  conflicts with DOM-011's per-application monotonic replay sequence and
  ADR-0017's per-application `realtime_sequence_domain`, and would create a
  second, divergent sequence system that P5-001 would have to reconcile with
  `application_revisions.realtime_sequence`.
- **Single-statement upsert with `RETURNING`**: rejected — no `RETURNING`
  precedent exists in the codebase and driver behavior differs; the
  three-statement form is byte-identical SQL on both backends and its
  correctness rests only on row-lock/writer-lock semantics both backends
  guarantee.
- **Seeding the high-water row in the migration**: rejected — production
  migrations create schema only (asserted by
  `TestProhibitedShellRowCatalog`); lazy creation inside the caller's
  transaction also keeps stream rows outside any seed/fixture policy.
- **Event-type enums or payload schemas in the primitive**: rejected — the
  done-when forbids feature policy in the primitive; opacity is enforced
  behaviorally (arbitrary types/payloads round-trip verbatim, including
  SQL-looking and non-JSON content) and structurally (the architecture rule
  above).
- **Placing the primitive in `internal/realtime`**: rejected for now —
  ADR-0002 scopes that root to domain event types and
  authorization/realtime ports (the P5-003 hub side); the durable
  storage-side primitive mirrors `internal/audit`'s own-root appender
  pattern. P5-001/P5-003 may revisit placement when the hub is built.

## Consequences

- P4-006 (atomic copy) and P4-007 (exact replace) integrate by calling
  `AppendTx` inside their content transaction with a caller-chosen stream
  (for example the application slug) and a caller-defined event type
  (`environment-replaced` is THEIR policy, not the primitive's); exactly-one-
  event and noop semantics remain their responsibility (DFF-006, ADR-0016).
- P5-001 generalizes per-feature emission and must reconcile the outbox
  per-stream high-water mark with `application_revisions.realtime_sequence`
  (DOM-011) — either by binding the stream to the application and treating
  the outbox mark as the realtime sequence domain, or by an explicit sync;
  that integration decision is deliberately NOT made here.
- Compaction (OPS-005) must never delete `outbox_streams` high-water rows
  (ADR-0017 section 7.2); event-row retention policy is a later, separate
  decision.
- Post-commit hub wakeup (P5-003) reads committed records through `Reader`;
  the primitive itself performs no wakeup, so a committed event is always
  durable before any notification could fire.
- Evidence: `make conformance SUITE=outbox_primitive` (7 cases × both
  backends: committed/rolled-back fixture atomicity, before-commit and
  after-commit failure injection, ordered per-stream replay with bounded
  pages, opaque type/payload round-trip, concurrent appenders) plus
  `internal/outbox` unit tests on both backends.
