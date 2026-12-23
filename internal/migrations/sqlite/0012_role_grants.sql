-- Migration 0012: role grant mapping (P2-002).
--
-- Migration 0003 created application_roles (reusable named roles) and
-- application_role_assignments (user-to-role assignments) as structure only.
-- This migration adds application_role_grants, the scoped-grant mapping that
-- makes a role a reusable bundle of grants (AUTH-004): each row attaches one
-- opaque scope string (the ADR-0028 vocabulary interpreted by internal/authz)
-- to one role. Deleting a role cascades to its grants and assignments through
-- the composite foreign key, so revocation of a role is immediate and
-- complete. Scope strings stay opaque to storage; validation of the
-- interpreted vocabulary belongs to the P2-002 issuance path, not to DDL.
--
-- Timestamps are TEXT in RFC3339Nano UTC, matching every other production
-- table on both backends (ARC-003).

CREATE TABLE application_role_grants (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    role_slug TEXT NOT NULL,
    scope TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, role_slug, scope),
    FOREIGN KEY (application_id, role_slug) REFERENCES application_roles (application_id, slug) ON DELETE CASCADE
);
