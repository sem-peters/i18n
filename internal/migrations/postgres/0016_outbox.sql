-- Migration 0016: generic transactional outbox (P4-005, RT-003).
--
-- Storage for the generic ordered outbox/change-feed primitive implemented in
-- internal/outbox. The primitive lets ANY feature insert durable, ordered
-- event records in the same database transaction as its own mutation, so a
-- committed mutation always leaves a replay record and a rolled-back mutation
-- leaves none (RT-003). It deliberately embeds NO copy-planning, no
-- environment-replaced, and no other feature policy: stream identity, event
-- type, and payload are caller-defined and opaque to the primitive (ADR-0050).
--
-- outbox_streams is the generic per-stream high-water mark (the
-- realtime_sequence_domain of ADR-0017 section 7.1 with a caller-defined
-- stream key): one row per stream, created lazily by the appender inside the
-- caller's transaction on the stream's first append, never seeded here.
-- Sequence allocation is an atomic increment of this row inside the same
-- transaction as the mutation, so concurrent same-stream appenders serialize
-- on the row (PostgreSQL) or the database writer lock (SQLite) and a rolled-
-- back transaction rolls the increment back with it — committed sequences
-- stay unique, monotonic, and gap-free per stream.
--
-- outbox_events holds the durable replay records. The primary key
-- (stream_id, sequence) both enforces per-stream sequence uniqueness and
-- serves the ordered replay read (stream_id = ? AND sequence > ? ORDER BY
-- sequence). There is deliberately NO foreign key from outbox_events to
-- outbox_streams and no cascade: outbox rows are outside every resource
-- cascade and every compaction (ADR-0017 section 7.2), and the primitive must
-- not depend on any feature's resource lifecycle.
--
-- Consistent with every other production migration, this file creates schema
-- only: both tables start empty (asserted on both backends by
-- TestProhibitedShellRowCatalog and the migrations conformance suite).

CREATE TABLE outbox_streams (
    stream_id TEXT PRIMARY KEY,
    last_sequence BIGINT NOT NULL
);

CREATE TABLE outbox_events (
    stream_id TEXT NOT NULL,
    sequence BIGINT NOT NULL,
    event_type TEXT NOT NULL,
    occurred_at TEXT NOT NULL,
    payload TEXT NOT NULL,
    PRIMARY KEY (stream_id, sequence)
);
