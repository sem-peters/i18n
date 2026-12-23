-- Migration 0009: durable API-008 write idempotency and the narrow
-- post-self-logout replay proof (P2-001).
--
-- idempotency_records is the durable, authoritative API-008 record (ADR-0011,
-- ADR-0019 section 2). Uniqueness is exactly (subject, operation,
-- application_scope, idempotency_key): the same ULID may be used independently
-- by two subjects, two operations, or two applications. States are running,
-- completed, recovery_required, and aborted; a crashed or uncertain running
-- operation is never automatically re-executed. Only the canonical request
-- payload hash and a bounded non-secret result summary are stored — never
-- large request payloads, translation values, or reusable secrets. Expiry
-- derives from the ULID timestamp plus the configured retention (400 days by
-- default, configurable longer with no maximum), so cleanup never makes an
-- expired key executable again.
--
-- logout_replay_records holds the ADR-0018 section 7 narrow post-self_logout
-- replay proof for the deferred localLogout operation: the non-secret session
-- key ID, the revoked session-ID hash, the revocation reason, the original
-- CSRF-token hash, and the original status. Raw session IDs, CSRF tokens,
-- cookies, and recovery links are never stored. Replay is eligible only for
-- revocationReason=self_logout with matching revoked session ID hash, ULID,
-- canonical payload hash, and original CSRF-token hash within retention.
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend, matching the
-- migration history table (ARC-003). Booleans are checked INTEGERs on SQLite
-- and BOOLEAN on PostgreSQL (ARC-003 backend-native types).

CREATE TABLE idempotency_records (
    subject TEXT NOT NULL,
    operation TEXT NOT NULL,
    application_scope TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('running', 'completed', 'recovery_required', 'aborted')),
    original_status INTEGER,
    summary TEXT,
    failure_code TEXT,
    failure_retryable INTEGER NOT NULL DEFAULT 0 CHECK (failure_retryable IN (0, 1)),
    failure_retry_after_seconds INTEGER,
    secret_redacted INTEGER NOT NULL DEFAULT 0 CHECK (secret_redacted IN (0, 1)),
    receipt_redacted INTEGER NOT NULL DEFAULT 0 CHECK (receipt_redacted IN (0, 1)),
    job_created_at TEXT,
    created_at TEXT NOT NULL,
    completed_at TEXT,
    expires_at TEXT NOT NULL,
    PRIMARY KEY (subject, operation, application_scope, idempotency_key)
);

CREATE INDEX idempotency_records_expiry ON idempotency_records (expires_at);

CREATE TABLE logout_replay_records (
    subject TEXT NOT NULL,
    operation TEXT NOT NULL,
    application_scope TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    session_key_id TEXT NOT NULL,
    session_id_hash TEXT NOT NULL,
    revocation_reason TEXT NOT NULL,
    csrf_token_hash TEXT NOT NULL,
    original_status INTEGER NOT NULL,
    completed_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    PRIMARY KEY (subject, operation, application_scope, idempotency_key)
);

CREATE INDEX logout_replay_records_expiry ON logout_replay_records (expires_at);
