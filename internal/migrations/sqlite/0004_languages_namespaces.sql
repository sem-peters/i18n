-- Migration 0004: application-owned languages and namespaces (P1-002,
-- structure only).
--
-- Languages belong to the application and form its ordered locale list with a
-- default source locale (DOM-004). Namespaces belong to the application and
-- automatically exist in every current and future environment (DOM-005).
-- Both carry an immutable slug/locale identity and a separate mutable display
-- name where applicable (DOM-002).
--
-- Prohibited shell rows (P1-002): there are deliberately NO
-- environment_languages or environment_namespaces tables. Language and
-- namespace availability in an environment is a virtual projection computed
-- at read time; no physical per-environment shell rows are created.

CREATE TABLE application_languages (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    locale TEXT NOT NULL,
    position INTEGER NOT NULL,
    is_default_source INTEGER NOT NULL DEFAULT 0 CHECK (is_default_source IN (0, 1)),
    catalog_entry TEXT,
    google_translate_code TEXT,
    created_at TEXT NOT NULL,
    PRIMARY KEY (application_id, locale),
    UNIQUE (application_id, position)
);

CREATE TABLE application_namespaces (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    slug TEXT NOT NULL,
    display_name TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (application_id, slug)
);
