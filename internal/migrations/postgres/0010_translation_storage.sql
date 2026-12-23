-- Migration 0010: environment-local translation key/value storage (P2-006;
-- requirements DOM-007, DOM-008, DOM-009, DOM-011, DOM-013).
--
-- (namespace, translationKey) is the logical identity across environments,
-- while key presence and values are environment-specific (DOM-007), so both
-- content tables carry environment_slug in their primary keys. The same key
-- text may exist in different namespaces and in different environments
-- independently.
--
-- Values are opaque exact UTF-8 text (DOM-008): the value column is TEXT NOT
-- NULL with no length or content CHECK. The 1 MiB byte limit (DOM-013), the
-- key grammar (DOM-007), and the missing-versus-empty semantics (DOM-009)
-- belong to the domain primitives (P2-006), not to DDL, because byte-length
-- semantics differ between backends (PostgreSQL length() counts characters,
-- not bytes). An empty string is a present, intentional value; a missing
-- value is the ABSENCE of a row, so no physical missing-value shell rows
-- exist and no key rows are created for empty shells.
--
-- Revision metadata (DOM-011): translation_values.version is the per-value
-- version for edit conflicts (starts at 1 and increments on each actual
-- change). environments.content_revision (migration 0005) is the environment
-- content revision the domain store advances on every actual content change.
-- translation_namespace_revisions holds the per-(environment, namespace)
-- content revision; its rows are created lazily on the first actual content
-- change in that scope, never as pre-created shell rows, so a fresh
-- environment still has zero translation rows of any kind.
--
-- Deletion storage effects (DOM-010) owned here for later deletion
-- acceptance: every translation row cascades on application deletion; key
-- rows cascade on environment or namespace deletion; value rows cascade on
-- key or language deletion. Cascade orchestration, impact counts,
-- confirmation, and public DELETE activation belong to P7-006, not to this
-- migration. Key grammar, exact-value semantics, and revision allocation
-- rules belong to the domain primitives (P2-006); this DDL carries structural
-- constraints only (PK, NOT NULL, FK).

CREATE TABLE translation_keys (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    environment_slug TEXT NOT NULL,
    namespace_slug TEXT NOT NULL,
    translation_key TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (application_id, environment_slug, namespace_slug, translation_key),
    FOREIGN KEY (application_id, environment_slug) REFERENCES environments (application_id, slug) ON DELETE CASCADE,
    FOREIGN KEY (application_id, namespace_slug) REFERENCES application_namespaces (application_id, slug) ON DELETE CASCADE
);

CREATE TABLE translation_values (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    environment_slug TEXT NOT NULL,
    namespace_slug TEXT NOT NULL,
    translation_key TEXT NOT NULL,
    locale TEXT NOT NULL,
    value TEXT NOT NULL,
    version BIGINT NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (application_id, environment_slug, namespace_slug, translation_key, locale),
    FOREIGN KEY (application_id, environment_slug, namespace_slug, translation_key) REFERENCES translation_keys (application_id, environment_slug, namespace_slug, translation_key) ON DELETE CASCADE,
    FOREIGN KEY (application_id, locale) REFERENCES application_languages (application_id, locale) ON DELETE CASCADE
);

CREATE INDEX translation_values_locale ON translation_values (application_id, environment_slug, locale);

CREATE TABLE translation_namespace_revisions (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    environment_slug TEXT NOT NULL,
    namespace_slug TEXT NOT NULL,
    content_revision BIGINT NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (application_id, environment_slug, namespace_slug),
    FOREIGN KEY (application_id, environment_slug) REFERENCES environments (application_id, slug) ON DELETE CASCADE,
    FOREIGN KEY (application_id, namespace_slug) REFERENCES application_namespaces (application_id, slug) ON DELETE CASCADE
);
