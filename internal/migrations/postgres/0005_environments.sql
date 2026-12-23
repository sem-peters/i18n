-- Migration 0005: environment identity and linear-order metadata (P1-002,
-- structure only).
--
-- Each application has a reorderable linear environment sequence with unique
-- slugs (DOM-006). The environment row carries identity (slug, display name),
-- its linear-order position, and its content revision (DOM-011). Predecessor
-- resolution is derived from the linear order by the domain primitives
-- (P1-009); this migration stores metadata only.
--
-- Prohibited shell rows (P1-002): a new environment has zero keys and zero
-- value rows. There are deliberately NO translation_keys or translation_values
-- tables yet, NO physical missing-value shell rows, and NO key rows for empty
-- shells. Environment-local translation key/value storage constraints arrive
-- as later versioned migrations (P2-006); missing cells are synthesized at
-- read/export time, never stored.

CREATE TABLE environments (
    application_id TEXT NOT NULL REFERENCES applications (id) ON DELETE CASCADE,
    slug TEXT NOT NULL,
    display_name TEXT NOT NULL,
    position INTEGER NOT NULL,
    content_revision BIGINT NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (application_id, slug),
    UNIQUE (application_id, position)
);
