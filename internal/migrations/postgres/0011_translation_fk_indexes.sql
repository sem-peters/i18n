-- Migration 0011: supporting indexes for the translation-table foreign keys
-- (P2-006 review round 2, perf M2 / finding F2).
--
-- Migration 0010 created the translation tables with their foreign keys but
-- no supporting indexes on the FK child columns, so every cascade delete from
-- a parent row (environment, namespace, language, application) seq-scanned
-- the translation tables (EXPLAIN-verified on PostgreSQL). This migration
-- adds the three missing child-side indexes; it deliberately does NOT modify
-- migration 0010, which may already be applied on existing databases.
--
-- Index shapes (review round 2 performance verification): each index leads
-- with the FK child columns the cascade delete looks up, but then CONTINUES
-- through every remaining primary-key column. A narrow index such as
-- (application_id, namespace_slug) would satisfy the cascade lookup but
-- competes with the primary key for full-identity lookups: PostgreSQL's
-- planner provably prefers the narrower index and applies the remaining
-- identity columns as a Filter, turning every single-key read and every
-- insert-time FK parent check into a scan of the whole namespace (measured:
-- 2,000-row value inserts went from ~20 ms to ~434 ms; EXPLAIN-verified).
-- Leading with the FK columns and continuing through the PK columns serves
-- both access paths with pure index conditions:
--
--   - translation_keys (application_id, namespace_slug, environment_slug,
--     translation_key): the (application_id, namespace_slug) prefix serves
--     the ON DELETE CASCADE child lookup when a namespace row is removed;
--     all four columns serve full-identity key lookups and the insert-time
--     FK parent check from translation_values.
--   - translation_values (application_id, locale, environment_slug,
--     namespace_slug, translation_key): the (application_id, locale) prefix
--     serves the cascade child lookup when a language row is removed; all
--     five columns serve full-identity value lookups.
--   - translation_namespace_revisions (application_id, namespace_slug,
--     environment_slug): the (application_id, namespace_slug) prefix serves
--     the namespace cascade; all three columns serve full-identity revision
--     lookups.
--
-- The environment-scoped FKs are already served by the primary keys, whose
-- leading columns are (application_id, environment_slug, ...).

CREATE INDEX translation_values_app_locale ON translation_values (application_id, locale, environment_slug, namespace_slug, translation_key);

CREATE INDEX translation_keys_app_namespace ON translation_keys (application_id, namespace_slug, environment_slug, translation_key);

CREATE INDEX translation_namespace_revisions_app_namespace ON translation_namespace_revisions (application_id, namespace_slug, environment_slug);

-- Migration 0010's translation_values_locale index leads with
-- (application_id, environment_slug, locale) — three of the five primary-key
-- columns. Like the narrow review-round-1 shapes above, it competes with the
-- primary key for full-identity value lookups: the planner can prefer it and
-- apply namespace_slug and translation_key as a Filter, scanning every value
-- of the (application, environment, locale) scope per lookup. This migration
-- therefore rebuilds it under the same name with the remaining primary-key
-- columns appended, preserving its (application_id, environment_slug,
-- locale) leading prefix for the locale-scoped reads (DeleteLocaleValues)
-- while making every full-identity lookup a pure index condition.

DROP INDEX translation_values_locale;

CREATE INDEX translation_values_locale ON translation_values (application_id, environment_slug, locale, namespace_slug, translation_key);
