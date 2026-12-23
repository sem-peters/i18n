-- Migration 0002: audit foundation (P1-002, schema only).
--
-- Storage for the durable, append-only audit event chain, its checkpoints,
-- and key metadata as specified by ADR-0014 and OPS-004. This migration
-- creates tables and constraints only: the AuditAppender implementation
-- (P1-005), operation-level emission (P2-012), and the HMAC chain,
-- checkpoint, compaction, and tamper-verification acceptance (P7-003) are
-- deliberately not implemented here. Key material is never stored beside the
-- database; audit_keys holds metadata only (ADR-0014).

CREATE TABLE audit_keys (
    key_id TEXT PRIMARY KEY,
    state TEXT NOT NULL CHECK (state IN ('active', 'retired')),
    created_at TEXT NOT NULL,
    retired_at TEXT
);

CREATE TABLE audit_events (
    sequence BIGINT PRIMARY KEY,
    occurred_at TEXT NOT NULL,
    schema_version TEXT NOT NULL,
    kind TEXT NOT NULL,
    actor_type TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    scope_type TEXT NOT NULL CHECK (scope_type IN ('instance', 'application')),
    scope_id TEXT,
    action TEXT NOT NULL,
    request_id TEXT,
    correlation_id TEXT,
    idempotency_key TEXT,
    content_revision BIGINT,
    structure_revision BIGINT,
    change_counts TEXT NOT NULL,
    previous_event_hash TEXT NOT NULL,
    key_id TEXT NOT NULL REFERENCES audit_keys (key_id),
    event_hmac TEXT NOT NULL
);

CREATE INDEX audit_events_scope ON audit_events (scope_type, scope_id);

CREATE INDEX audit_events_action ON audit_events (action);

CREATE TABLE audit_checkpoints (
    sequence BIGINT PRIMARY KEY,
    first_retained_sequence BIGINT NOT NULL,
    last_compacted_sequence BIGINT NOT NULL,
    last_compacted_hash TEXT NOT NULL,
    previous_checkpoint_hash TEXT NOT NULL,
    created_at TEXT NOT NULL,
    key_id TEXT NOT NULL REFERENCES audit_keys (key_id),
    checkpoint_hmac TEXT NOT NULL
);
