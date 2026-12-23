-- Migration 0003: applications, memberships, grants, and approved revision
-- metadata (P1-002, structure only).
--
-- Application identity with an instance-unique immutable slug and a separate
-- mutable display name (DOM-002), direct memberships (DOM-001), the role and
-- direct-grant structure consumed by P1-006/P2-002, and the approved revision
-- metadata of DOM-011: the application structure revision and the monotonic
-- per-application realtime sequence. No behavior is implemented here; slug
-- grammar validation and revision allocation rules belong to the domain
-- primitives, not to DDL.

CREATE TABLE applications (
    id TEXT PRIMARY KEY,
    slug TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE application_memberships (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, user_id)
);

CREATE TABLE application_roles (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    slug TEXT NOT NULL,
    display_name TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, slug)
);

CREATE TABLE application_role_assignments (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role_slug TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, user_id, role_slug),
    FOREIGN KEY (application_id, role_slug) REFERENCES application_roles (application_id, slug) ON DELETE CASCADE
);

CREATE TABLE application_grants (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    scope TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, user_id, scope)
);

CREATE TABLE application_revisions (
    application_id TEXT PRIMARY KEY REFERENCES applications (id) ON DELETE CASCADE,
    structure_revision BIGINT NOT NULL DEFAULT 1,
    realtime_sequence BIGINT NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);
