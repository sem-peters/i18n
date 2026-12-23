# i18n Control Plane Specification

**Status:** Approved product direction for v1  
**Date:** 2026-12-21  
**License:** Apache-2.0  
**Companion document:** `docs/implementation-plan.md`

The key words **must**, **must not**, **should**, and **may** are normative. Requirement IDs are stable and are referenced by the implementation plan.

## 1. Status and Scope

This specification defines a self-hostable translation control plane, not a full Crowdin feature clone. It covers the server, PostgreSQL and SQLite persistence, a browser SPA, and an agent-friendly CLI.

The product direction was established through a structured decision interview and then tightened through an independent consistency review. Review-derived decisions and their rationale are recorded in section 16. There are no known unresolved contradictions in the approved decisions. Details explicitly listed in section 14 are delegated implementation choices and must not be treated as approval to change the behavior defined here.

### Primary goals

- Simple, low-resource, single-node self-hosting.
- High-throughput, revisioned bulk reads and writes.
- Fine-grained delegated access for users and machine keys.
- Safe environment comparison and promotion.
- Live collaboration without silent data loss.
- Equivalent SPA and CLI core workflows, with first-class AI-agent ergonomics.

## 2. Goals and Non-Goals

### 2.1 V1 non-goals

The following are explicitly outside v1:

- Multi-node high availability, horizontal scaling, and multi-tenant SaaS operation.
- Organizations above applications and mandatory teams within applications.
- Translator comments, screenshots, glossaries, translation memory, tasks, and translation quality-review workflows.
- ICU/plural editing and structured rich-text validation.
- Indefinite old/new value history, restore, and rollback.
- Arbitrary value substring search, full-text search, and external search engines.
- Android, iOS, and other mobile SDK export formats.
- SAML and LDAP.
- Explicit authorization deny rules and individual-translation-key ACLs.
- Locale or environment fallback during fetches.
- Cross-application diffs and copies, arbitrary-source environment copies, and namespace-selective environment copies.
- Nested per-locale JSON imports.
- Character-level live cursors and typing indicators.

These exclusions do not prevent later versions from adding features behind compatible API and storage boundaries.

## 3. Architecture and Deployment

- **ARC-001 — Single-node v1.** The supported v1 topology is one application instance on one self-hosted node, scaled vertically. Multi-replica operation is not required. Module and storage boundaries should preserve a path to later HA work. **Verify:** the deployment guide describes one supported topology and does not claim HA support.

- **ARC-002 — One artifact, SQLite default.** Ship one Go binary and container image for both databases. Embedded SQLite is the zero-configuration default; configuration selects PostgreSQL. Embed migrations, SPA assets, health checks, and backend-appropriate Docker Compose examples in the project. Supported server artifacts are `linux/amd64` and `linux/arm64` binaries and containers; other server targets are best-effort and unsupported. **Verify:** the same release artifact passes clean-node installation and the conformance suite with SQLite and PostgreSQL, including embedded migrations, SPA assets, health checks, and both Compose examples.

- **ARC-003 — Full database parity.** SQLite and PostgreSQL must implement every v1 feature and pass the same correctness, concurrency, migration, backup/restore, and performance acceptance suites on equivalent reference hardware. Neither backend may expose different product semantics. **Verify:** a shared conformance suite runs unchanged against both backends in CI and release certification.

- **ARC-004 — Modular Go monolith.** Use a modular Go monolith with explicit domain, storage, API, realtime, job, SPA-asset, and CLI boundaries. Avoid distributed services in v1. **Verify:** an ADR records module dependencies and prohibited dependency cycles.

- **ARC-005 — Externalized configuration.** Support optional documented YAML, environment-variable overrides, and secret-file references. Validate configuration at startup and print only a redacted effective configuration. Default to a local SQLite path. Give `i18nctl` separate named-profile configuration with protected permissions. **Verify:** configuration tests cover precedence, invalid values, secret redaction, and both database selections.

- **ARC-006 — Default stack with ADRs.** Recommend Go `net/http` and `database/sql` where practical, a pure-Go SQLite driver for portable binaries, `pgx` for PostgreSQL, React with Vite and TypeScript, and Cobra for `i18nctl`. Select exact versions at implementation start. Replacements require a short ADR; behavioral and performance tests remain authoritative. **Verify:** ADRs and lockfiles identify the approved stack.

- **ARC-007 — Open-source license.** License the application under Apache-2.0 and verify dependency license compatibility. **Verify:** the repository contains the license and dependency license reporting.

## 4. Domain Model and Lifecycle

### 4.1 Resource model

An installation contains instance-wide users and applications. Applications are the highest-level customer resource. Each application owns languages, namespaces, environments, memberships, roles, and API keys. Environments contain environment-specific key presence and language values within the application-owned namespace set.

- **DOM-001 — Direct application membership.** Users authenticate instance-wide and receive memberships directly on applications. A separate instance-administrator capability manages the installation. Do not add an organization tier or mandatory team layer. **Verify:** membership and isolation tests cover multiple applications and instance administration.

- **DOM-002 — Stable resource naming.** Every application, environment, and namespace has a short lowercase ASCII slug and a separate mutable display name. Slugs are immutable in v1. Application slugs are instance-unique; environment and namespace slugs are unique within their application. The exact grammar must be fixed by an ADR under section 14 before public API implementation. **Verify:** validation, uniqueness, immutability, URL, CLI, and permission-reference tests pass.

- **DOM-003 — Explicit application creation.** Only an instance administrator may create an application. Creation requires a unique slug, display name, at least one predefined or custom language, a default source locale, and an existing initial Owner user, defaulting to the creator. The initial Owner receives full application-level grants. The application creates zero namespaces and environments unless they are explicitly defined in the same request. Do not generate sample content, hidden default stages, public self-service creation, or implicit memberships beyond the initial Owner. **Verify:** creation authorization, initial-Owner assignment, minimal and fully specified requests, and implicit-resource tests pass.

- **DOM-004 — Application-owned languages.** Provide a predefined language catalog mapped to Google Translate codes and allow custom languages. Mark custom or otherwise unmapped languages as unsupported for auto-translation and show a warning. Each application owns an ordered language list and a default source locale. Adding a language makes it available in every environment with missing values; removing one follows DOM-010. Reordering changes display/export order only, but increments the application structure revision. **Verify:** catalog, custom-language warning, add/remove, source reassignment, ordering, and revision tests pass.

- **DOM-005 — Application-owned namespaces.** Namespaces belong to the application and automatically exist in every current and future environment. Adding or deleting a namespace is an application-level operation. Populated deletion requires impact counts, explicit confirmation, cascading deletion across environments, and an audit event. **Verify:** current/future environment tests and cascade authorization tests pass on both databases.

- **DOM-006 — Manual linear environments.** Each application has a reorderable linear environment sequence with unique slugs. “Previous environment” means the immediate predecessor at execution time. Creation, reordering, and diffing never change values; copy is always explicit. A new environment contains every application namespace and language but zero keys and values. **Verify:** creation, insertion, reordering, predecessor resolution, and empty-shell tests pass. Reordering must invalidate dependent copy receipts through DOM-011.

- **DOM-007 — Translation identity and key syntax.** Within an application, `(namespace, translationKey)` is the logical identity across environments; key presence and values are environment-specific. The same key text may exist in different namespaces. Rename or namespace move is a deletion plus creation in v1. Keys are 1–255 characters, case-sensitive, and match `^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$`. Do not trim or normalize them. **Verify:** boundary lengths, case, punctuation, duplicate, cross-namespace, rename, diff, and copy tests pass.

- **DOM-008 — Opaque exact values.** A value is an opaque UTF-8 string and may contain empty text, newlines, Markdown, HTML, and placeholders. Reject invalid UTF-8. Otherwise preserve bytes exactly: no trimming, case folding, Unicode normalization, line-ending conversion, ICU parsing, or rich-text validation. Diffs and concurrency comparisons use exact equality. **Verify:** Unicode, CRLF/LF, whitespace, empty-string, markup, and invalid-UTF-8 tests pass.

- **DOM-009 — Missing is distinct; no fallback.** Missing means no value has been supplied; an empty string is intentional. Diffs distinguish them. Fetch APIs return exact stored content and must not substitute another locale or environment in v1. **Verify:** fetch, diff, export, and auto-translation eligibility tests distinguish missing from empty and prove that no fallback occurs.

- **DOM-010 — Confirmed cascading deletion.** Deletion shows impact counts and requires explicit confirmation. Application deletion cascades to its contents; environment deletion removes only that environment and re-links the linear order without copying; namespace or language deletion cascades across every environment; key deletion is environment-local. Reassign a default source language before deleting it, revoke affected grants, and retain audit metadata. **Verify:** lifecycle tests cover every resource, middle-environment deletion, source-language protection, grant revocation, and audit records.

- **DOM-011 — Hierarchical revisions and revision vectors.** Maintain per-value versions for edit conflicts; namespace and environment content revisions for snapshots and eligibility checks; an application structure revision for namespaces, ordered languages/default source, and environment order; and a monotonic per-application sequence for realtime replay. Every export carries a revision vector containing its relevant content revision, application structure revision, and an export-structure hash computed from the ordered locale list and namespace set. Environment-only reordering increments the application structure revision but does not change the export-structure hash. Copy receipts bind source/target content revisions and the application structure revision; exact-replace receipts follow DFF-007. Unrelated applications must not invalidate an operation. **Verify:** concurrency tests cover independent values, descendant changes, language and environment ordering, structure-only exports, replay ordering, receipt invalidation, and cross-application isolation.

- **DOM-012 — Structured search only.** Support environment, namespace, locale, missing/empty state, exact-key, and key-prefix filters with cursor pagination and deterministic ordering on both databases. Do not provide arbitrary value substring or full-text search in v1. **Verify:** the same filter conformance suite passes on SQLite and PostgreSQL, including pagination under concurrent insertion.

- **DOM-013 — Safety limits without tenant quotas.** Cap each value at 1 MiB of UTF-8. Cap each atomic bulk upsert at 10,000 values or 32 MiB of decoded JSON, whichever is reached first. Large exports, diffs, and replacements use streaming or staging rather than this small-upsert limit. The focused workload is a benchmark target, not a hard application, language, namespace, or key quota. **Verify:** boundary tests and memory tests cover accepted and rejected sizes and verify that large streamed operations remain bounded.

### 4.2 Lifecycle summary

| Operation | Required behavior |
|---|---|
| Create application | Explicit metadata, languages, and source; no implicit namespaces or environments |
| Create namespace | Application-level; appears in every current and future environment |
| Create environment | Insert into the linear order; empty keys/values with the full application structure |
| Add language | Application-wide; values start missing in every environment |
| Reorder environments | Changes future predecessor resolution only; increments structure revision |
| Delete key | Environment-local, confirmed, audited |
| Delete environment | Confirmed; re-link order without copying |
| Delete namespace/language | Confirmed cascade across all environments |
| Copy environment | Immediate predecessor to target only; full reviewed mirror |

## 5. Identity, Authorization, and API Keys

- **AUTH-001 — Local and OIDC identity.** Support instance-wide local email/password accounts using Argon2id and OIDC single sign-on. Map external identities to the same users, application memberships, roles, and audit history. **Verify:** local, OIDC, account-linking, disabled-user, and revocation tests pass.

- **AUTH-002 — Default-deny scoped allows.** Authorization is default deny; multiple allow grants union. Read and write grants are independent. Do not add explicit deny rules or individual-key ACLs in v1. **Verify:** authorization tests cover grant union, independence, default denial, and cache invalidation.

- **AUTH-003 — Scope matrix.** Enforce the following minimum scopes and inheritance:

| Action | Smallest scope | Required behavior |
|---|---|---|
| Create application | Instance | Instance administrator only; assign an existing initial Owner under DOM-003 |
| Read content | One namespace in one environment | Environment/application grants include descendants |
| Write/upsert | One namespace in one environment | Environment/application grants include descendants; read is not implied |
| Auto-translate | One namespace in one environment | Requires source read, target write, and auto-translate on every selected namespace |
| Diff | Requested read scope | Requires read on the complete source and target request scope |
| Copy previous environment | Whole environment | Requires source read, target read, and target copy; application scope includes all environments |
| Exact replace | Whole environment | Requires target read and target write at environment scope, plus a valid DFF-007 receipt |
| Manage namespaces/languages | Application | Separate structure-management grant |
| Manage application/environments | Application | Separate settings, ordering, and deletion grant |
| Manage members/roles/API keys | Application | Separate trusted access-administration grant |
| Read audit | Application or instance | Only records within the granted scope are returned |

  No action has an individual-translation-key scope in v1. **Verify:** a table-driven authorization suite exercises every row, inheritance path, and denied scope on both API clients.

- **AUTH-004 — Custom roles and direct grants.** Applications may define reusable named roles containing scoped grants. Users and API keys may receive roles or direct grants. Provide Viewer, Translator, Maintainer, and Owner as creation templates, not immutable restrictions. Instance administration remains separate. **Verify:** role editing, direct grants, template creation, and immediate revocation tests pass.

- **AUTH-005 — Separate management powers.** Split application/settings/environment management, namespace/language management, member/role/API-key administration, and audit reading into distinct grants. **Verify:** holding one management grant does not authorize the others.

- **AUTH-006 — Trusted application access administrators.** A holder of application access administration may delegate any role or scope within that same application, including scopes they do not personally hold. They must not delegate across applications or to instance administration. Audit every delegation and protect the last application owner from removal. **Verify:** delegation, cross-application escalation, instance escalation, audit, and last-owner tests pass.

- **AUTH-007 — Application-owned API keys.** API keys belong to applications and are managed through the dedicated access-administration permission. Their grants remain stable when the creator leaves. Creation, rotation, scope change, and revocation are audited. **Verify:** creator departure, scope stability, and management authorization tests pass.

- **AUTH-008 — API-key secret lifecycle.** Generate at least 256 bits of randomness, store only a keyed hash, and show the secret once. Support optional expiration, disable/revoke, audited rotation with a short configurable overlap, last-used metadata, and immediate scope/revocation enforcement through cache invalidation. **Verify:** entropy, hash-only storage, one-time display, expiry, rotation overlap, revocation, and cache-invalidation tests pass.

- **AUTH-009 — Fail-closed direct requests.** Reject an entire direct fetch or write with 403 when any requested resource exceeds the caller’s grants. Never silently narrow an export or partially apply an atomic write. Collection listings may contain only authorized items; unauthorized single-resource lookups may return 404 to avoid enumeration. **Verify:** mixed-scope reads, writes, exports, and list-versus-direct tests pass.

- **AUTH-010 — Instance-administrator boundary.** Instance administrators may manage installation configuration and users, create applications, configure the global provider credential, and perform backup, retention, upgrade, and recovery operations. They have full application access for support and recovery. Application access administrators have no instance-level powers. The initial application Owner receives full application grants but no instance grants. **Verify:** instance-versus-application privilege tests, application creation, global configuration, support access, and audit tests pass.

## 6. REST and Bulk API

- **API-001 — Versioned REST contract.** Provide resource-oriented HTTP/JSON endpoints under `/v1` with an OpenAPI contract, cursor pagination, revision/ETag support, structured errors, API-008 idempotency for every public REST resource-mutation endpoint (excluding login, OIDC, and offline bootstrap flows), and streamed JSON or NDJSON for large operations. **Verify:** contract tests, generated-client tests, error-schema tests, and idempotent retry tests pass.

- **API-002 — Revisioned snapshot reads.** A bulk export represents one atomic DOM-011 revision vector across the requested scope, including while streamed. Return `Content-Revision`, `Structure-Revision`, and `Export-Structure-Hash` metadata plus an ETag; support conditional requests and gzip; and allow a complete environment or namespace fetch in one operation without pagination-induced duplicates or omissions. For uncompressed responses, compute a strong ETag from the schema version, requested scope/format, content revision, export-structure hash, and uncompressed payload. For gzip responses, emit the corresponding weak ETag and `Vary: Accept-Encoding`; conditional GET uses weak comparison. Ordered-language or namespace changes must change the export-structure hash and ETag. Environment-only reordering changes `Structure-Revision` but need not change the content-export ETag. **Verify:** concurrent-edit, structure-only change, compression-variant, conditional-request, and snapshot-consistency tests pass.

- **API-003 — Disk-backed export snapshots.** Inside a consistent read transaction, materialize the requested revision vector’s canonical payload into a bounded, access-controlled temporary file; capture its revision metadata and ETag and release the database transaction before streaming and optional compression. Enforce cleanup and temporary-storage limits on both backends. **Verify:** slow-client tests show that database transactions are released and memory/temporary storage remain bounded.

- **API-004 — Atomic bounded bulk upsert.** Offer idempotent bulk-upsert batches up to DOM-013 limits. Commit all items or none, support per-value base revisions, and never delete omitted keys or values. Allow key creation only in existing authorized namespaces. **Verify:** conflict, rollback, omission, key-creation, idempotency, and size-boundary tests pass.

- **API-005 — Separate exact replace.** Provide exact replacement separately from upsert using the complete canonical desired-state algorithm in DFF-007. It is environment-scoped and requires a diff preview, valid receipt, and expected target/structure revisions under DFF-004 through DFF-007. **Verify:** omitted-key deletion, omitted-namespace/locale rejection, null-versus-empty behavior, all-null key presence, stale receipt, authorization, rollback, and retry tests pass.

- **API-006 — Canonical imports only.** Accept only the versioned lossless canonical JSON/NDJSON representation for machine imports and upserts. Do not infer key structure, deletions, or missing states from nested per-locale JSON. **Verify:** schema-version, malformed-input, unknown-field, and duplicate-key tests pass.

- **API-007 — Lossless and convenience exports.** Provide a canonical lossless format preserving namespace, key, locale, missing-versus-empty state, and revision. Also provide per-locale nested JSON for runtime integration; missing values are omitted and empty strings remain present. Document that convenience exports are not round-trip-safe and that nested objects can be ambiguous for literal dotted keys. **Verify:** golden exports cover missing, empty, dotted keys, Unicode, revisions, and gzip.

- **API-008 — Idempotency scope, replay, and expiry.** Require ULID idempotency keys. Uniqueness is scoped by subject, operation, and application (or instance); a canonical request-payload hash includes the target, filters, and body. For the same key and payload hash, execute once using single-flight coordination, make concurrent callers wait, and replay the original status and bounded result summary. Result summaries must never contain reusable secrets; a secret-producing first response may display a secret once, while every replay returns only non-secret status and metadata. The same key with a different payload hash returns 409. A completed idempotency lookup occurs before receipt-expiry or revision-staleness checks so a valid retry cannot reapply or look stale merely because its own commit advanced the revision. Retain idempotency metadata and bounded result summaries for 400 days by default, with longer configurable retention; do not retain large request payloads. After the applicable retention, reject the expired ULID with 410 and never silently execute it again. Job-result expiry has the additional rule in TR-007. **Verify:** concurrent single-flight, payload mismatch, scope isolation, own-commit retry, retention expiry, clock-skew, and no-reexecution tests pass.

## 7. Diff, Copy, and Exact Replace

- **DFF-001 — Directional environment diff.** Allow any two distinct environments in the same application to be compared in either direction. Cross-application diff is outside v1. **Verify:** direction, identical-environment rejection, and cross-application authorization tests pass.

- **DFF-002 — Full-state change taxonomy.** For source → target, source-only keys are target creations and target-only keys are target deletions. For shared keys, compare every application language: source-only values are creations, target-only values are deletions, unequal present values are modifications, and missing versus empty remains distinct. Return value-level details and key-level summaries. **Verify:** a golden matrix covers every creation, modification, deletion, missing, and empty case.

- **DFF-003 — Previous-environment full mirror.** Copy permits only the immediate predecessor as source and mirrors the entire target. After apply, target keys and language values exactly match the source across all namespaces, including creations, modifications, deletions, and missing values. Always require the full diff review workflow. **Verify:** predecessor enforcement, full-mirror equality, missing-value propagation, and deletion tests pass.

- **DFF-004 — Expiring preview receipts.** Return summary counts, paginated details, and a full diff export with an opaque receipt whose validity is fixed at 15 minutes and is never extended by record retention. Bind the receipt to operation, source, target, scope, relevant content revisions, application structure revision, and a change-set hash; exact replace additionally binds the desired-payload hash under DFF-007. First-time apply revalidates permissions, receipt validity, revisions, and hashes inside the transaction. Stale state returns 409 and requires a fresh preview. A retry first uses API-008: a completed matching request replays its original result, while a new apply with an expired receipt is rejected even if its audit record remains retained. **Verify:** validity versus retention, tampering, source/target edits, reordering, permission changes, hash mismatch, own-commit retry, concurrent retry, and expiry tests pass.

- **DFF-005 — Atomic optimistic apply.** Apply copy and exact replace in one database transaction. If any content, structure, or desired-payload value bound by the receipt changed since preview, reject a first-time apply without writes. Publish realtime events only after commit so users never observe a partial mirror. **Verify:** failure-injection and concurrent-edit tests prove all-or-nothing behavior on both databases.

- **DFF-006 — Set-based large copy and replace.** Stage the reviewed diff with backend-appropriate temporary storage and execute set-based inserts, updates, and deletes in one transaction; do not use row-by-row ORM writes. Emit exactly one durable `environment-replaced` outbox event in the same transaction. Over 10 reference 200,000-value copy runs and 10 reference 200,000-value exact-replace runs per backend, use the tenth sorted duration for nearest-rank p95 and require apply wall time below 10 seconds and write-lock time below 5 seconds, temporary storage below 1 GiB per operation, PERF-004 memory compliance, and post-compaction database size no more than 1.25× an equivalent freshly loaded desired-state database. The compaction procedure is published under PERF-005. **Verify:** separate copy and exact-replace suites prove atomicity, resource budgets, and exactly one durable post-commit event per apply on both backends; WebSocket client convergence is verified separately under RT-002.

- **DFF-007 — Complete desired-state exact replace.** Accept a streamed or staged complete canonical desired-state snapshot for the whole target environment, not another environment; DOM-013's small-upsert limit does not apply. Every application namespace must be present, even when empty, and every included key must explicitly contain every application locale as a string, `null` for missing, or an empty string. An omitted key deletes that key; an omitted namespace or locale is a validation error. A key whose locales are all `null` remains present with missing values, while an omitted key is absent. This operation does not create or delete namespaces or languages. Diff the desired payload against the current target using DFF-002. The receipt binds operation, target and scope, target content revision, application structure revision, SHA-256 of the canonical desired payload, and the resulting change-set hash; there is no source-environment revision. Apply requires environment-scoped target read/write, follows API-008 and DFF-005/DFF-006, and leaves the target exactly equal to the desired snapshot. **Verify:** golden tests cover omitted-key deletion, omitted-namespace/locale rejection, null versus empty, all-null key presence, payload and structure staleness, authorization, rollback, concurrent retry, post-apply equality, and the large exact-replace certification in DFF-006.

## 8. Auto-Translation

- **TR-001 — Google credentials.** Support Google only in v1 behind a provider interface. An instance administrator may configure a shared key; authorized application managers may override it with an application-specific key. Encrypt reusable keys at rest, never return them through APIs, and audit their use. **Verify:** precedence, encryption, redaction, authorization, rotation, and audit tests pass.

- **TR-002 — Source selection.** Use the application default source locale unless the job explicitly selects another Google-supported locale. Read source values from the same environment and scope. Skip and report entries whose source value is missing or empty; never substitute another environment. **Verify:** default/override, missing/empty source, custom locale, and cross-environment isolation tests pass.

- **TR-003 — Target eligibility and scope.** Select a target environment with optional namespace and target-locale filters. Fill missing values by default; include intentionally empty values only when explicitly requested. Never overwrite non-empty values in v1. Skip unsupported custom locales and report warnings. **Verify:** eligibility, filter authorization, empty-inclusion, non-empty protection, and unsupported-locale tests pass.

- **TR-004 — Direct execution.** Start auto-translation directly without a dry-run, confirmation step, or character budget. This is an explicitly accepted cost risk. Provider usage and job outcomes must still be reported and audited. **Verify:** job-start tests confirm that no extra approval gate exists and that usage reporting remains present.

- **TR-005 — Atomic background apply.** Run as a background job, stage all accepted provider results, and apply them through the storage port in one bounded-memory database transaction. Bind the job to every relevant source and target namespace content revision, the application structure revision, a placeholder-policy hash, and an effective provider-configuration hash. Any final provider failure, output-validation failure, cancellation before apply, or change to a bound value aborts the database apply without partial values. Provider calls already made may still be billable. For acceptance, use a fake provider to stage 10,000 keys × 19 target locales = 190,000 results; over 10 runs use the tenth sorted duration for nearest-rank p95 and require apply wall time below 10 seconds, write-lock time below 5 seconds, temporary storage below 1 GiB, PERF-004 memory compliance, and post-compaction database size no more than 1.25× an equivalent freshly loaded desired-state database. **Verify:** failure injection at every stage, each bound-revision change, resource budgets, and accurate job reporting pass on both databases.

- **TR-006 — Placeholder protection.** Support application-configured placeholder patterns and defaults for common forms such as `{{name}}`, `${name}`, `%s`, and `{0}`. Restore tokens after translation and require the same token multiset; word order may change. A mismatch fails the atomic job without database writes and identifies the key/locale. **Verify:** placeholder tests cover repetition, reordering, missing tokens, extra tokens, custom patterns, and rollback.

- **TR-007 — Bounded retries and idempotent recovery.** Retry network errors, 429, and 5xx responses a small configurable number of times with exponential backoff, jitter, and `Retry-After` support. Do not retry permanent 4xx errors. Any final failure aborts the apply. While its API-008 record is valid, reusing the same idempotency key and payload recovers the same job/result rather than starting billable work again. At or after the configured job-result expiry (30 days by default) but before idempotency expiry, return the original job ID/state with `result_expired=true` and make no provider calls. At or after idempotency expiry, return 410 and make no provider calls; this rule takes precedence when both boundaries are equal. Configuration must reject idempotency retention shorter than job-result retention. An intentional whole-job rerun requires a new explicit request and fresh ULID. **Verify:** fake-provider tests cover every error class, retry ceiling, backoff, concurrent recovery, default and configured retention, exact/equal expiry boundaries, invalid retention ordering, and proof that retries never start duplicate billable work.

- **TR-008 — Deduplication and optional application cache.** Always deduplicate exact source-text/target-locale pairs within a job. Optionally enable an application-scoped persistent cache keyed by provider, source and target locales, exact text, and placeholder policy. Support TTL and purge; never share cached content across applications by default. **Verify:** call-count, cache-key, TTL, purge, and cross-application isolation tests pass.

- **TR-009 — Job lifecycle and cancellation.** Expose `queued`, `running`, `applying`, `succeeded`, `failed`, and `canceled` states with provider progress and final skip/error/usage reports. Cancellation before apply prevents database writes but cannot refund calls already made; once applying starts, cancellation returns 409. Publish value events only after the single commit. **Verify:** state-machine, authorization, cancellation-race, progress, and post-commit event tests pass.

## 9. Realtime Collaboration

- **RT-001 — Live updates with optimistic conflicts.** Broadcast every committed edit immediately. Each update carries its base value revision; concurrent updates to the same value produce a 409 conflict and present the latest value for explicit resolution. Different keys or language values remain independent. Do not silently overwrite, merge prose, or use exclusive edit locks. **Verify:** same-value races, different-value independence, reconnect, and conflict-resolution tests pass.

- **RT-002 — Authorized WebSocket replay.** Use authenticated WebSocket subscriptions filtered by the caller’s current scopes. Publish monotonic revisions and persist a bounded change feed so reconnecting clients can replay missed events. If the requested feed position has compacted, perform an atomic snapshot resynchronization. **Verify:** scope filtering, permission revocation, gap detection, replay, compaction, and resync tests pass.

- **RT-003 — Transactional outbox.** Insert ordered change-feed events in the same database transaction as the content change. After commit, wake the in-memory WebSocket hub; use a relay/polling fallback for missed wakeups and restart recovery. Reconnect replay reads the durable feed and compaction follows OPS-005. **Verify:** crash and failure-injection tests find neither uncommitted events nor committed changes without replay records.

- **RT-004 — Ephemeral presence only.** Show which authorized users are viewing an environment or namespace in the SPA. Presence is ephemeral and scope-filtered. Do not add character-level cursors, typing indicators, comments, or threads in v1. **Verify:** presence join/leave, disconnect, expiry, and authorization tests pass.

## 10. SPA and CLI Clients

- **CLT-001 — Embedded React SPA.** Build a routed React + TypeScript SPA for tables, inline editing, diff review, permission management, and live updates. Compile it to static assets embedded in the Go binary/container; production must not require a separate Node.js server. **Verify:** the single artifact serves the SPA and API, and client routes work on reload.

- **CLT-002 — Separate native CLI.** Ship `i18nctl` from the same Go module and release as the server for `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`, and `windows/amd64`; other CLI targets are best-effort and unsupported. It uses only public HTTP/WebSocket APIs and shares generated types with the SPA. **Verify:** release builds and public-contract tests run on every supported target in the release matrix.

- **CLT-003 — Core workflow parity and CLI recovery.** Both clients cover application, environment, namespace, language, translation, bulk import/export, diff/copy, auto-translation and job status, memberships, roles, API keys, and audit workflows permitted by the caller. The CLI must provide on-demand `sync`: on invocation it uses conditional canonical snapshot requests with `If-None-Match` and the returned revision vector/ETag, treats 304 as unchanged, and atomically replaces its local snapshot on 200; compacted replay also falls back to this snapshot. No background detection is required. Presence is SPA-only; realtime `watch` remains optional, but if provided it emits authorized replayed events as NDJSON. **Verify:** a shared end-to-end workflow suite runs through both clients, including CLI `sync` after copy and exact replace with 304, 200, and compacted-replay cases.

- **CLT-004 — Agent-first CLI contract.** Version stable JSON/NDJSON output and error schemas; table output is for humans. Provide concise help, examples, deterministic exit codes, non-interactive mode, automatic pagination, stdin/file bulk payloads, and ULID idempotency options with replay/409/410 handling. Accept secrets through environment variables or protected files, never required command-line arguments. **Verify:** golden stdout/stderr/exit-code tests, non-TTY tests, help examples, and secret-leak scans pass.

- **CLT-005 — CLI authentication.** Agents use application API keys from environment variables or protected configuration. Humans can use local login or an OIDC device flow. Support named profiles, short-lived user tokens, OS keyring or 0600 storage, and `login`, `logout`, and `status` commands. **Verify:** both flows, token expiry/refresh, profile isolation, file permissions, and argument/redaction tests pass.

- **CLT-006 — Accessibility and UI language.** Meet WCAG 2.2 AA for core SPA workflows, including keyboard operation, visible focus, screen-reader labels, and diffs not conveyed by color alone. Preserve Unicode and RTL translation content. Keep SPA controls and navigation English-only in v1. **Verify:** automated accessibility checks plus manual keyboard and screen-reader acceptance tests pass.

## 11. Performance and Resource Acceptance

- **PERF-001 — Reference dataset and node.** Run acceptance tests on 2 vCPU and 4 GiB RAM with 25 applications × 4 environments × 50 namespaces × 200 keys per namespace per environment × 20 locales. This is 10,000 keys and 200,000 stored values per environment and 20 million stored values overall. Every reference value is present and non-empty; missing and empty states are covered in separate correctness suites rather than silently changing the performance dataset. A namespace fetch contains 4,000 values. Run the same tests for SQLite and PostgreSQL on equivalent hardware. **Verify:** the versioned generator recreates the dataset and records its schema, seed, and value-size distribution.

- **PERF-002 — Sustained mixed load.** For 60 minutes, offer 1,000 requests/second in one-second intervals: 95% canonical uncompressed-JSON namespace reads, 4% metadata reads, and 1% single-value writes, with 100 authorized WebSocket clients. Namespace-read server time starts when request headers are parsed and ends when the final response byte is handed to the kernel, excluding client think time and network download time. Use nearest-rank percentiles over per-request samples, include errors and timeouts, and require namespace-read p95 below 150 ms and total errors below 0.1%. The runner must prove that the offered load was maintained and report achieved goodput. **Verify:** the benchmark report includes raw latency samples, throughput, errors, WebSocket delivery, compression/format settings, and backend identity for the full run.

- **PERF-003 — Cold full export.** Separately test a canonical uncompressed-JSON 200,000-value full-environment export after service and database restart with empty application caches. Measure through the final byte handed to the kernel, including snapshot materialization. Over 10 cold runs, nearest-rank p95 uses rank `ceil(0.95 × 10) = 10`, so it is the tenth (maximum) sorted duration and must be below 1 second. **Verify:** all 10 durations, the percentile calculation, and the cache/restart procedure are recorded for each backend.

- **PERF-004 — Memory ceiling.** Measure the combined application and database cgroup `memory.current`, excluding the operating system. During the sustained run, collect one-second samples and require nearest-rank p95 below 3 GiB and no sample above 3.5 GiB. After 30 minutes without traffic, collect one-minute samples for 15 minutes and require their mean below 1 GiB. **Verify:** raw memory samples, cgroup boundaries, sampling rules, and pass/fail calculations cover the entire sustained run and idle cooldown for each backend.

- **PERF-005 — Benchmark integrity.** Publish the dataset generator, value-size distribution, request scripts, warm-up rules, concurrency, timeout handling, backend-specific compaction procedure, and all raw results. Use nearest-rank percentile rank `ceil(p × N)` with `p` expressed as a fraction; every 10-run p95 benchmark therefore uses the tenth sorted duration. Do not hide required work behind an unrepresentative cache or exclude errors/timeouts from the measurements. Performance tuning must not weaken correctness or authorization tests. **Verify:** another operator can reproduce every pass/fail result from repository commands.

## 12. Security and Operations

- **SEC-001 — Session security.** Use same-origin HttpOnly, SameSite cookies for the SPA with CSRF protection and restrictive CORS, adding the Secure attribute according to the SEC-003 mode table. Use OIDC state, nonce, and PKCE; Argon2id for local passwords; login rate limits; and session rotation/revocation. Give the CLI short-lived tokens with protected refresh storage in an OS keyring or 0600 file. Do not store tokens in browser localStorage. **Verify:** all cookie modes, session, CSRF, CORS, OIDC, rate-limit, revocation, and token-storage tests pass.

- **SEC-002 — Offline administrator bootstrap.** Require an operator with deployment and database access to run an explicit server-bootstrap command for a local email or OIDC identity. It produces a one-time setup credential or recovery link, disables public first-user signup, rotates recovery state, revokes relevant sessions, and writes audit events. Ship no default password. **Verify:** initial setup, recovery, one-time use, session revocation, and audit tests pass.

- **SEC-003 — Explicit encryption policy.** An unencrypted database volume is allowed at the operator’s risk. Reusable Google/OIDC credentials and scheduled backups remain encrypted. HTTPS deployments must use TLS 1.2 or later. Provide credential-key rotation and backup-encryption procedures. Apply this authentication mode table:

| Deployment mode | SPA cookie authentication | CLI local/OIDC login | API-key access |
|---|---|---|---|
| HTTPS with TLS 1.2+ | Supported with Secure, HttpOnly, SameSite cookies and CSRF | Supported | Supported |
| Loopback HTTP, explicit development mode | Supported without Secure; HttpOnly, SameSite, and CSRF remain required | Supported on loopback | Supported |
| Non-loopback plain HTTP, explicit insecure opt-in | Disabled because Secure cookies cannot be used safely | Disabled | Allowed only by the same explicit opt-in; credentials traverse plaintext at the operator’s risk |

  **Verify:** every deployment mode, secret-at-rest inspection, backup inspection, cookie behavior, disabled-login behavior, and rotation drills pass.

- **SEC-004 — Configurable overload protection.** Use documented token buckets for authentication and per-user/API-key traffic, separate limits for expensive exports/writes/jobs, bounded WebSocket and background-job concurrency, body limits, and database/provider timeouts. Return 429 or 503 with `Retry-After` where appropriate. Defaults must still permit PERF-002. **Verify:** limit, retry-header, load-shedding, health, and benchmark-compatibility tests pass.

- **OPS-001 — Scheduled encrypted local backups.** Provide consistent online backup and restore commands for SQLite and PostgreSQL, scheduled local-filesystem backups with retention and encryption, and a documented restore to a fresh node. Acceptance-test a reference-dataset restore with RPO at most 24 hours and RTO at most 4 hours. **Verify:** both backends pass backup consistency, encryption, retention, restore, and timed recovery drills.

- **OPS-002 — Controlled upgrades and compatible contracts.** Provide upgrade preflight checks, a pre-upgrade backup, transactional schema migrations where supported, and post-upgrade health checks. Brief single-node restart downtime is allowed. Keep REST `/v1` and versioned CLI JSON contracts compatible within a major release; test current and previous minor CLI/server pairs and document restricted downgrade paths. **Verify:** upgrade, failed-preflight, migration, rollback-policy, health, and client-compatibility tests pass.

- **OPS-003 — Operational telemetry.** Expose protected Prometheus metrics, liveness/readiness endpoints, structured JSON logs with request/correlation IDs, and optional OTLP tracing. Measure API latency/throughput, database and cache behavior, WebSocket connections/replay gaps, job states, and provider usage. Redact secrets and translation content by default. **Verify:** metric, log-redaction, tracing, authorization, and health-endpoint tests pass.

## 13. Retention and Audit

- **OPS-004 — Operation-level audit.** Keep a persistent, tamper-evident audit stream for sign-in, membership, role, API-key, translation-write, copy, auto-translation, and administrative actions, including actors, scopes, revisions, and change counts. Use parent events and counts for large bulk operations rather than millions of duplicate child records. Keep audit separate from the bounded realtime feed. Do not store indefinite old/new value history. **Verify:** audit completeness, actor/scope accuracy, tamper detection, bulk-size behavior, and retention tests pass.

- **OPS-005 — Tiered retention.** Apply these defaults:

| Data | Default retention or validity |
|---|---:|
| Diff/exact-replace preview receipt validity | 15 minutes, fixed |
| Receipt/idempotency metadata and bounded result summaries | 400 days |
| Realtime replay feed | 7 days |
| Job status and full results | 30 days; API-008 job metadata follows the 400-day row |
| Operation-level audit metadata | 400 days |
| Presence | Ephemeral; remove on disconnect/expiry |

  The instance administrator may configure longer metadata, replay, job, and audit retention, but may not extend preview-receipt validity. Configuration must keep idempotency retention greater than or equal to job-result retention and must reject an invalid ordering. Idempotency expiry uses the configured retention and ULID timestamp under API-008; at equal job-result and idempotency boundaries, the 410 rule in TR-007 takes precedence. Retention changes must not imply old/new value history. Compaction must preserve replay correctness by forcing snapshot resync when needed. **Verify:** validity-versus-retention, default and configured job-expiry boundaries, equal-boundary precedence, invalid retention ordering, compaction, configuration, resync, and audit-retention tests pass.

## 14. Delegated Implementation Decisions

The following details require an ADR, public documentation, and tests before dependent tasks are marked done; they are not open product conflicts:

1. Exact Go, React, driver, and other library versions.
2. The precise short-slug grammar and custom locale-tag grammar beyond the approved constraints.
3. Predefined language catalog entries and their Google Translate mappings.
4. Canonical JSON property names, canonicalization used for payload hashes, error codes, OpenAPI operation paths, and schema-versioning mechanics within the approved behavior.
5. Default retry counts/backoff ceilings, API-key rotation overlap, cache TTL, rate limits, concurrency limits, timeouts, temporary-storage limits, and accepted ULID clock skew.
6. Backup scheduling/retention defaults and encryption tooling, provided OPS-001 targets are met.
7. The audit tamper-evidence mechanism.
8. Benchmark value-size distribution, key-length distribution, client think-time model, and backend-specific compaction implementation, provided the fixed dataset shape and DFF-006, TR-005, and PERF-001–PERF-005 targets are met.

## 15. Requirement Index

Primary phases below are non-exhaustive; the task `REQ` tags in the implementation plan are authoritative.

| Category | IDs | Primary implementation phases |
|---|---|---|
| Architecture | ARC-001–ARC-007 | 0–2, 5, 8–9 |
| Domain | DOM-001–DOM-013 | 1–4, 6–7, 9 |
| Identity and authorization | AUTH-001–AUTH-010 | 1–2, 7–9 |
| REST and bulk API | API-001–API-008 | 0, 2–4, 8–9 |
| Diff and copy | DFF-001–DFF-007 | 3–5, 9 |
| Auto-translation | TR-001–TR-009 | 1, 6, 9 |
| Realtime | RT-001–RT-004 | 2, 4–6, 9 |
| Clients | CLT-001–CLT-006 | 2–9 |
| Performance | PERF-001–PERF-005 | 0, 3–4, 6, 8–9 |
| Security and operations | SEC-001–SEC-004, OPS-001–OPS-005 | 1–2, 5–9 |

A requirement is complete only when its implementation, public documentation, both-database conformance coverage where applicable, client coverage where applicable, and acceptance evidence are all present.

## 16. Review-Derived Decision Log

These decisions resolve gaps found during consistency review. They are normative for v1 and include their rationale so later agents do not accidentally reverse them.

| ID | Decision | Rationale |
|---|---|---|
| RD-001 | Exact replace consumes a complete canonical desired-state snapshot under DFF-007. | Separates uploaded desired state from predecessor-only environment copy and makes omissions, deletion, missing values, and receipt hashes deterministic. This option was explicitly selected during review. |
| RD-002 | Only instance administrators create applications; the creator assigns an existing initial Owner under DOM-003 and AUTH-010. | An application-scoped grant cannot authorize a resource that does not yet exist. Instance-only creation prevents untrusted resource consumption while preserving delegated application administration afterward. |
| RD-003 | Preview validity remains 15 minutes; API-008 uses ULIDs, single-flight replay, and separate 400-day idempotency metadata retention. | Prevents stale reviews and duplicate applies or billable jobs without requiring indefinite large-payload storage. Completed idempotency lookup precedes stale-revision checks so a request's own commit cannot invalidate its retry. |
| RD-004 | Exports carry the DOM-011 revision vector and API-002 ETag rules. | Makes structure-only changes and conditional requests deterministic while avoiding unnecessary content-cache invalidation from environment-only reordering. |
| RD-005 | SEC-003 defines HTTPS, loopback-HTTP, and non-loopback-HTTP authentication modes. | Secure cookies cannot protect non-loopback plain HTTP. Disabling interactive login in that mode makes the accepted plaintext risk explicit instead of implying safe browser authentication. |
| RD-006 | DFF-006, TR-005, and PERF-001–PERF-005 define objective percentiles, memory samples, and large-apply budgets. | Converts “typical” and unspecified resource checks into reproducible pass/fail acceptance. The budgets provide headroom on the reference 2-vCPU/4-GiB node; they are targets to validate, not claims of measured performance. |
| RD-007 | ARC-002 and CLT-002 define explicit server and CLI release matrices. | Covers common self-hosted servers and developer machines without promising untested platform support. |
| RD-008 | CLI `watch` remains optional, and auto-translation apply must be atomic and bounded-memory but need not reuse the copy algorithm. | Preserves the approved client scope and avoids unnecessary coupling between provider jobs and environment-copy storage. |
| RD-009 | Job-result retention is configurable with a 30-day default; idempotency retention must be at least as long, and idempotency expiry takes precedence at equal boundaries under TR-007. | Removes the contradiction between fixed expiry text and configurable retention while making same-key behavior deterministic at every boundary. |
| RD-010 | CLT-003 requires on-demand CLI `sync` using conditional canonical snapshot requests; realtime `watch` remains optional. | Gives CLI users a concrete recovery mechanism through the existing API-002 conditional-export contract without implying automatic non-watch push detection. |
