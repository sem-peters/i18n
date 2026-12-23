# Production schema

The production schema is owned exclusively by the versioned, embedded
migrations in [`internal/migrations`](../internal/migrations) (task P1-002).
It is the sole schema source: harness fixtures never count as production
migrations, and later tasks extend the schema only through new versioned
migration files. Both backends carry the same logical schema in separate file
sets (`internal/migrations/sqlite/*.sql`, `internal/migrations/postgres/*.sql`)
so each can use native types; timestamps are TEXT in RFC3339Nano UTC on both
backends, matching the migration history table.

Apply status at any moment:

```sql
SELECT version, name, applied_at FROM schema_migrations ORDER BY version;
```

## Migration chain

| Version | Name | Contents |
|---|---|---|
| 1 | `identity` | `users`, `sessions` |
| 2 | `audit` | `audit_keys`, `audit_events`, `audit_checkpoints` |
| 3 | `applications` | `applications`, `application_memberships`, `application_roles`, `application_role_assignments`, `application_grants`, `application_revisions` |
| 4 | `languages_namespaces` | `application_languages`, `application_namespaces` |
| 5 | `environments` | `environments` |
| 6 | `local_credentials` | `local_credentials`, `session_csrf_tokens` |
| 7 | `oidc` | `oidc_identities`, `oidc_flow_states` |
| 8 | `bootstrap` | `bootstrap_state`, `bootstrap_credentials`, `instance_secrets` |
| 9 | `idempotency` | `idempotency_records`, `logout_replay_records` (P2-001) |
| 10 | `translation_storage` | `translation_keys`, `translation_values`, `translation_namespace_revisions` (P2-006) |
| 11 | `translation_fk_indexes` | supporting indexes for the translation-table foreign keys (P2-006 review round 2) |
| 12 | `role_grants` | `application_role_grants` (P2-002) |
| 13 | `role_assignment_index` | supporting index for the role-assignment foreign keys (P2-002 review round 1) |
| 14 | `api_keys` | `application_api_keys`, `application_api_key_grants`, `application_api_key_role_assignments` (P2-004) |
| 15 | `api_key_fk_indexes` | supporting indexes for the API-key child-table foreign keys — `application_api_key_grants_key (api_key_id, application_id, scope)`, `application_api_key_role_assignments_key (api_key_id, application_id, role_slug)` (P2-004 review round 1, perf M2) |
| 16 | `outbox` | `outbox_streams`, `outbox_events` — the generic transactional outbox primitive (P4-005, RT-003, ADR-0050) |

Plus `schema_migrations` (version, name, applied_at), created and maintained
by the storage migrator itself.

## Tables

### Identity

- **`users`** — instance-wide user directory. `id` (ULID, PK), `email`
  (unique), `display_name`, **`is_instance_administrator`** (the
  instance-administrator marker column: identity data only — persisted by
  P1-005, enforced by P2-001), `disabled`, `created_at`, `updated_at`.
- **`sessions`** — opaque SPA sessions. `id_hash` (SHA-256 of the session ID;
  raw IDs are never stored), `user_id` → `users`, `family_id` (rotation
  family), `state` (`active`/`rotated`/`revoked`/`expired`), expiry columns,
  `rotated_to_hash`, `revocation_reason`, `revoked_at`.

### Audit foundation (schema only — no appender yet)

- **`audit_keys`** — HMAC key metadata (`key_id`, `state`, `created_at`,
  `retired_at`). Key material is never stored beside the database (ADR-0014).
- **`audit_events`** — the append-only chain: `sequence` (PK), `occurred_at`,
  `schema_version`, `kind`, `actor_type`/`actor_id`, `scope_type`
  (`instance`/`application`)/`scope_id`, `action`, `request_id`,
  `correlation_id`, `idempotency_key`, `content_revision`,
  `structure_revision`, `change_counts` (bounded canonical JSON),
  `previous_event_hash`, `key_id` → `audit_keys`, `event_hmac`.
  Phase 1 deviation (P1-005, documented): the current emitters (identity
  login/session/OIDC events and the bootstrap/recovery appends) leave
  `request_id`, `correlation_id`, and `idempotency_key` NULL — the HTTP layer
  does not propagate request or correlation IDs into the identity service yet.
  The columns are part of the authenticated canonical HMAC input, so a future
  task populates them without a schema change; until then they are NULL on
  every row.
- **`audit_checkpoints`** — retention-compaction anchors: `sequence` (PK),
  `first_retained_sequence`, `last_compacted_sequence`,
  `last_compacted_hash`, `previous_checkpoint_hash`, `created_at`, `key_id`,
  `checkpoint_hmac`.

### Applications, memberships, grants (structure only)

- **`applications`** — `id` (ULID, PK), `slug` (instance-unique, immutable),
  `display_name` (mutable), timestamps.
- **`application_memberships`** — direct user→application membership;
  PK (`application_id`, `user_id`).
- **`application_roles`** — custom roles per application; PK
  (`application_id`, `slug`).
- **`application_role_assignments`** — user→role; PK (`application_id`,
  `user_id`, `role_slug`), FK to `application_roles`.
- **`application_grants`** — direct grants; PK (`application_id`, `user_id`,
  `scope`).
- **`application_role_grants`** — scoped grants bundled into a role (P2-002,
  migration 12); PK (`application_id`, `role_slug`, `scope`), FK to
  `application_roles`.
- **`application_revisions`** — approved revision metadata (DOM-011): one row
  per application with `structure_revision` (default 1) and
  `realtime_sequence` (default 0).

### Application-owned API keys (P2-004 — migration 14)

- **`application_api_keys`** — one row per application-owned API key
  (AUTH-007/AUTH-008): `id` (ULID, PK), `application_id` (FK→`applications`
  CASCADE), `name`, `key_prefix` (non-secret display prefix), `key_hash`
  (keyed HMAC-SHA-256 of the secret, UNIQUE — the raw secret is never
  stored), `state` (`active`/`disabled`/`revoked`), `created_by` (creator
  subject ID — a user ID or an API-key ID — as plain metadata, no FK, so
  grants stay stable when the creator leaves), `created_at`, `expires_at` (nullable), `last_used_at` (nullable),
  `rotated_at` (nullable), `previous_key_hash`/`previous_valid_until`
  (nullable rotation-overlap previous secret).
- **`application_api_key_grants`** — direct grants to an API key (the API-key
  subject dimension of AUTH-004); PK (`application_id`, `api_key_id`,
  `scope`), FK to `application_api_keys`.
- **`application_api_key_role_assignments`** — role assignments to an API key;
  PK (`application_id`, `api_key_id`, `role_slug`), FK to `application_api_keys`
  and to `application_roles` (roles are shared with users).

Both child tables also carry a leading-`api_key_id` supporting index added by
migration 15 (`application_api_key_grants_key`,
`application_api_key_role_assignments_key`), so the `ON DELETE CASCADE` from
`application_api_keys` (which looks children up by `api_key_id` alone) is
index-served rather than seq-scanning (P2-004 review round 1, perf M2; same
defect class migration 13 fixed for role assignments).

### Application-owned structure

- **`application_languages`** — the application's ordered locale list:
  `locale`, `position` (unique per application), `is_default_source`,
  `catalog_entry` (NULL = custom), `google_translate_code` (NULL =
  unmapped); PK (`application_id`, `locale`).
- **`application_namespaces`** — application-owned namespaces; PK
  (`application_id`, `slug`), mutable `display_name`.
- **`environments`** — environment identity + linear order: `slug`,
  `display_name`, `position` (unique per application — the linear order),
  `content_revision` (default 0 — the environment content revision advanced by
  the P2-006 translation store on each actual content change, DOM-011); PK
  (`application_id`, `slug`).

### Translation storage (environment-local content, P2-006 — migration 10)

- **`translation_keys`** — environment-local key presence (DOM-007):
  `application_id`, `environment_slug`, `namespace_slug`, `translation_key`,
  timestamps; PK (`application_id`, `environment_slug`, `namespace_slug`,
  `translation_key`). `(namespace, translationKey)` is the logical identity
  across environments; presence is environment-specific. FKs cascade on
  application, environment, and namespace deletion.
- **`translation_values`** — exact opaque UTF-8 values (DOM-008):
  `application_id`, `environment_slug`, `namespace_slug`, `translation_key`,
  `locale`, `value` (TEXT NOT NULL — an empty string is a present, intentional
  value), `version` (per-value version for edit conflicts, default 1,
  DOM-011), timestamps; PK (`application_id`, `environment_slug`,
  `namespace_slug`, `translation_key`, `locale`). FKs cascade on application,
  key, and language deletion. A missing value is the ABSENCE of a row
  (DOM-009), never a stored shell.
- **`translation_namespace_revisions`** — per-(environment, namespace) content
  revision (DOM-011): `application_id`, `environment_slug`, `namespace_slug`,
  `content_revision`, `updated_at`; PK (`application_id`, `environment_slug`,
  `namespace_slug`). Rows are created lazily on the first actual content
  change in that scope — never as pre-created shell rows — so a fresh
  environment has zero translation rows of any kind.

### Translation-storage indexes (migration 11, P2-006 review round 2)

Every translation-table index leads with the FK child columns its cascade
delete looks up and then continues through all remaining primary-key columns,
so cascade child lookups and full-identity lookups are both pure index
conditions on both backends (a narrow FK-only index measurably regressed
PostgreSQL planning — see ADR-0029):

- `translation_keys_app_namespace` on `translation_keys
  (application_id, namespace_slug, environment_slug, translation_key)` —
  serves the namespace-cascade child lookup via its
  `(application_id, namespace_slug)` prefix.
- `translation_values_app_locale` on `translation_values (application_id,
  locale, environment_slug, namespace_slug, translation_key)` — serves the
  language-cascade child lookup via its `(application_id, locale)` prefix.
- `translation_values_locale` on `translation_values (application_id,
  environment_slug, locale, namespace_slug, translation_key)` — rebuilt in
  migration 11 from migration 10's narrower three-column shape; serves the
  locale-scoped reads (`DeleteLocaleValues`) via its
  `(application_id, environment_slug, locale)` prefix.
- `translation_namespace_revisions_app_namespace` on
  `translation_namespace_revisions (application_id, namespace_slug,
  environment_slug)` — serves the namespace-cascade child lookup via its
  `(application_id, namespace_slug)` prefix.

The 1 MiB per-value limit, the 10,000-value/32 MiB bulk-upsert limit
(DOM-013), the key grammar (DOM-007), and the missing-versus-empty semantics
(DOM-009) belong to the domain primitives (P2-006), not to DDL, because
byte-length semantics differ between backends (`length()` counts characters,
not bytes, on both). The DDL carries structural constraints only.

### Transactional outbox (generic primitive, P4-005 — migration 16)

- **`outbox_streams`** — the generic per-stream sequence high-water mark
  (ADR-0017 §7.1's `realtime_sequence_domain` with a caller-defined stream
  key): `stream_id` (PK), `last_sequence`. Rows are created lazily by the
  `internal/outbox` appender inside the caller's transaction on a stream's
  first append — the migration seeds nothing. Sequence allocation is an
  atomic increment of this row in the same transaction as the mutation, so
  committed sequences are unique, monotonic, and gap-free per stream on both
  backends. These rows sit outside every resource cascade and all compaction
  (ADR-0017 §7.2).
- **`outbox_events`** — the durable ordered replay records: `stream_id`,
  `sequence`, `event_type`, `occurred_at` (TEXT RFC3339Nano UTC), `payload`;
  PK (`stream_id`, `sequence`) enforces per-stream sequence uniqueness and
  serves the ordered replay read (`stream_id = ? AND sequence > ? ORDER BY
  sequence`) as a pure index condition. Stream identity, event type, and
  payload are caller-defined and opaque — the primitive embeds no
  copy-planning or `environment-replaced` policy (ADR-0050). There is
  deliberately no foreign key to `outbox_streams` and no cascade.

### Deliberately absent (prohibited shell rows)

There are **no** `environment_languages` or `environment_namespaces` tables,
no physical missing-value shell rows, and no key rows for empty shells.
Language and namespace availability in an environment is a virtual projection
synthesized at read time, and a missing translation value is the absence of a
row (DOM-009). Migrations create schema only — every table except
`schema_migrations` starts empty; the conformance suite
(`make conformance SUITE=migrations`) asserts this catalog on both backends.

## Conventions

- IDs are TEXT ULIDs; revisions and sequences are BIGINT.
- Timestamps are TEXT in RFC3339Nano UTC on both backends.
- Booleans are checked INTEGER (0/1) on SQLite and BOOLEAN on PostgreSQL.
- Foreign keys use `ON DELETE CASCADE` where the domain cascades (DOM-010);
  SQLite enforces them because the adapter enables `foreign_keys` on every
  connection.
- Slug/key grammar, missing-versus-empty semantics, and revision allocation
  rules belong to the domain primitives (P1-006, P2-006), not to DDL; the
  schema carries structural constraints only (PK, NOT NULL, UNIQUE, FK,
  state CHECKs).
