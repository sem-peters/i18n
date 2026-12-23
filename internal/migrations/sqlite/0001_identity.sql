-- Migration 0001: identity foundation (P1-002).
--
-- Instance-wide users and opaque SPA sessions (DOM-001, AUTH-001, ADR-0018
-- section 3). The instance-administrator marker column is identity data only:
-- P1-005 persists it and P2-001 enforces it; no authorization behavior is
-- implemented by this migration. Local credential material and OIDC links are
-- added by P1-003/P1-004 as later versioned migrations.
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend, matching the
-- migration history table, so timestamp semantics cannot drift between
-- SQLite and PostgreSQL (ARC-003). Session IDs are stored only as SHA-256
-- hashes (ADR-0018 section 3.1).

CREATE TABLE users (
    id TEXT PRIMARY KEY,
    email TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    is_instance_administrator INTEGER NOT NULL DEFAULT 0 CHECK (is_instance_administrator IN (0, 1)),
    disabled INTEGER NOT NULL DEFAULT 0 CHECK (disabled IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE sessions (
    id_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    family_id TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('active', 'rotated', 'revoked', 'expired')),
    created_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    idle_expires_at TEXT NOT NULL,
    absolute_expires_at TEXT NOT NULL,
    rotated_to_hash TEXT REFERENCES sessions (id_hash),
    revocation_reason TEXT,
    revoked_at TEXT
);

CREATE INDEX sessions_user_id ON sessions (user_id);

CREATE INDEX sessions_family_id ON sessions (family_id);
