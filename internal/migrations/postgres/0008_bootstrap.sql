-- Migration 0008: offline bootstrap, recovery, and durable key storage (P1-005).
--
-- bootstrap_credentials holds the one-time setup/recovery credentials of
-- ADR-0018 section 6 and ADR-0019 section 3: a credential is "bs1_" plus 43
-- unpadded base64url characters from 256 random bits, only its keyed
-- HMAC-SHA-256 hash is stored, validity is 15 minutes, and the credential is
-- single-use. States are issued, consumed, rotated, revoked, and expired;
-- only issued may transition to consumed, a replacement moves the old
-- credential to rotated, recovery/disable moves it to revoked, and
-- now >= expires_at moves it to expired. Terminal states never return to
-- issued. Consumption, recovery-state rotation, session revocation, and the
-- minimal durable audit append commit in one transaction before success is
-- returned.
--
-- instance_secrets holds durable server key material (the Argon2id password
-- pepper, the OIDC PKCE derivation key, the audit HMAC key, and the bootstrap
-- credential HMAC key) so a restart no longer orphans credential material
-- (P1-003/P1-004 used ephemeral per-boot keys). Material is encrypted at
-- rest with AES-256-GCM when an operator-provided key-encryption key is
-- configured (secrets.masterKeyFile, ADR-0003 secret-file rules); without a
-- KEK the material is stored encoded with an explicit warning, which SEC-003
-- permits at the operator's risk for an unencrypted database volume. Audit
-- key metadata stays in audit_keys (migration 0002); the audit HMAC key
-- material itself lives here, never beside the database in plaintext when a
-- KEK is configured (ADR-0014).
--
-- Timestamps are TEXT in RFC3339Nano UTC on every backend, matching the
-- migration history table (ARC-003).

-- bootstrap_state is a singleton row (id is always 1) that makes the
-- one-time bootstrap guard atomic. The bootstrap transaction inserts this row
-- first; the primary-key uniqueness is the guard, so two concurrent bootstraps
-- cannot both succeed — one INSERT commits and the other fails with a unique
-- violation that maps to ErrBootstrapAlreadyCompleted. This is race-free on
-- both backends without a read-then-write COUNT check (which is a TOCTOU race
-- under read-committed isolation on PostgreSQL). The guard targets bootstrap
-- completion specifically, not the instance-administrator marker, so it does
-- not constrain later instance-administrator management (AUTH-010).
CREATE TABLE bootstrap_state (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    completed_at TEXT NOT NULL
);

CREATE TABLE bootstrap_credentials (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    credential_hash TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('issued', 'consumed', 'rotated', 'revoked', 'expired')),
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    consumed_at TEXT
);

CREATE INDEX bootstrap_credentials_user_id ON bootstrap_credentials (user_id);

CREATE INDEX bootstrap_credentials_state ON bootstrap_credentials (state);

CREATE TABLE instance_secrets (
    name TEXT PRIMARY KEY,
    material TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
