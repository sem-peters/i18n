-- Migration 0014: application-owned API keys and their grants (P2-004).
--
-- application_api_keys holds one row per application-owned API key (AUTH-007,
-- AUTH-008). Only the keyed HMAC-SHA-256 hash of the secret is stored
-- (key_hash), never the raw secret; the raw secret is shown exactly once at
-- creation/rotation and is never persisted or replayed (API-008). key_prefix
-- is a non-secret identification prefix safe to list and display. The state
-- column carries the lifecycle (active, disabled, revoked); expires_at is the
-- optional expiration; last_used_at is the last-used metadata; created_by is
-- the creator's stable subject ID (a user ID or an API-key ID) recorded as
-- plain metadata with NO foreign key, so the key and its grants remain stable
-- when the creator leaves (AUTH-007).
--
-- Rotation overlap (AUTH-008): rotating a key moves the current hash into
-- previous_key_hash, valid until previous_valid_until (a short configurable
-- overlap), while key_hash carries the new secret's hash. During the overlap
-- both secrets authenticate; after it only the new one does.
--
-- application_api_key_grants and application_api_key_role_assignments are the
-- API-key subject dimension of the AUTH-004 grant model, mirroring
-- application_grants and application_role_assignments but keyed by api_key_id
-- (API keys are not instance users, so the user-FK tables cannot hold them).
-- Roles themselves stay shared in application_roles/application_role_grants:
-- a role is assignable to both users and API keys. Deleting an API key or an
-- application cascades to its grants and assignments through the foreign keys,
-- so revocation is immediate and complete.
--
-- Timestamps are TEXT in RFC3339Nano UTC on both backends (ARC-003). Scope
-- strings stay opaque to storage; the interpreted vocabulary belongs to the
-- issuance path, not to DDL.

CREATE TABLE application_api_keys (
    id TEXT PRIMARY KEY,
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    key_prefix TEXT NOT NULL,
    key_hash TEXT NOT NULL UNIQUE,
    state TEXT NOT NULL CHECK (state IN ('active', 'disabled', 'revoked')),
    created_by TEXT,
    created_at TEXT NOT NULL,
    expires_at TEXT,
    last_used_at TEXT,
    rotated_at TEXT,
    previous_key_hash TEXT,
    previous_valid_until TEXT
);

CREATE INDEX application_api_keys_application ON application_api_keys (application_id, id);
CREATE INDEX application_api_keys_previous_hash ON application_api_keys (previous_key_hash);

CREATE TABLE application_api_key_grants (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    api_key_id TEXT NOT NULL REFERENCES application_api_keys (id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, api_key_id, scope)
);

CREATE TABLE application_api_key_role_assignments (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    api_key_id TEXT NOT NULL REFERENCES application_api_keys (id) ON DELETE CASCADE,
    role_slug TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, api_key_id, role_slug),
    FOREIGN KEY (application_id, role_slug) REFERENCES application_roles (application_id, slug) ON DELETE CASCADE
);

CREATE INDEX application_api_key_role_assignments_app_role ON application_api_key_role_assignments (application_id, role_slug, api_key_id);
