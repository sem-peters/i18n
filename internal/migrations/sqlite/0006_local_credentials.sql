-- Migration 0006: local credential material and session-bound CSRF state
-- (P1-003).
--
-- Local email/password credential material lives in its own table so OIDC-only
-- users (P1-004) can exist without a local password and so credential rows
-- share the users table lifecycle through the foreign key. password_hash holds
-- the complete versioned Argon2id PHC string (ADR-0018 section 4); the keyed
-- pepper is never stored in the database.
--
-- Session-bound CSRF token state is keyed by the session ID hash (ADR-0018
-- section 3.2): only the SHA-256 hash of the 256-bit token is stored, with its
-- expiry, so validation never needs the raw token at rest. Rotation of a
-- session creates a new session row and therefore a fresh CSRF binding.
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend, matching the
-- migration history table (ARC-003).

CREATE TABLE local_credentials (
    user_id TEXT PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    password_hash TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE session_csrf_tokens (
    session_id_hash TEXT PRIMARY KEY REFERENCES sessions (id_hash) ON DELETE CASCADE,
    token_hash TEXT NOT NULL,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);
