# ADR 0029: P2-006 translation storage semantics

- **Status:** Ratified by the plan owner (round-1 review). §5 (DOM-013 decoded-size accounting: raw string bytes, not JSON wire text) is RATIFIED — the 10K-item cap and 1 MiB/value cap still bound memory, and the HTTP wire-body bound is P3-005 scope.
- **Date:** 2026-12-22
- **Requirements:** DOM-007, DOM-008, DOM-009, DOM-011, DOM-013
- **Tasks/Evidence:** P2-006. Task reference only; no requirement is marked complete. DOM-013 (contributions; completion remains with P9-009 traceability).

## Context

P2-006 must deliver the translation storage semantics that every later
translation, diff, copy, exact-replace, and auto-translation task builds on:
the DOM-007 key grammar and environment-local presence, DOM-008 exact opaque
UTF-8 values, the DOM-009 missing-versus-empty distinction, DOM-011 value
versions and scope revisions, and the DOM-013 safety limits. P1-002 reserved
the storage shape ("environment-local translation key/value storage arrives as
later versioned migrations (P2-006) with storage constraints only") and P1-009
reserved the `environments.content_revision` column ("stays 0 until
translation value storage arrives with P2-006"). This ADR records the storage
and semantics decisions, including one cross-task coordination decision
(section 8).

## Decisions

### 1. Migration 0010 `translation_storage` (both backends)

Production migration **0010** creates three tables with identical logical DDL
on SQLite and PostgreSQL (no backend-native type divergence is needed — there
are no boolean columns):

- **`translation_keys`** — environment-local key presence.
  PK (`application_id`, `environment_slug`, `namespace_slug`,
  `translation_key`). FKs: direct `application_id` → `applications` ON DELETE
  CASCADE, plus composite (`application_id`, `environment_slug`) →
  `environments` and (`application_id`, `namespace_slug`) →
  `application_namespaces`, both ON DELETE CASCADE.
- **`translation_values`** — exact values with per-value versions.
  PK (`application_id`, `environment_slug`, `namespace_slug`,
  `translation_key`, `locale`). Columns include `value TEXT NOT NULL` and
  `version BIGINT NOT NULL DEFAULT 1`. FKs: direct → `applications` CASCADE,
  composite → `translation_keys` CASCADE, and (`application_id`, `locale`) →
  `application_languages` CASCADE. Index on (`application_id`,
  `environment_slug`, `locale`) for locale-scoped operations.
- **`translation_namespace_revisions`** — per-(environment, namespace) content
  revision. PK (`application_id`, `environment_slug`, `namespace_slug`).
  FKs cascade on application, environment, and namespace deletion.

The column is named `translation_key` (not `key`) because `KEY` is an SQLite
keyword; this avoids any backend identifier-quoting divergence. Multiple
cascade paths from `applications` to the same row (direct and transitive via
environments/namespaces/languages) are safe on both backends — a row already
removed by one path is a zero-row no-op on the next — and are proven by the
conformance cascade cases on both backends.

### 2. Grammar, value semantics, and limits live in the domain layer, not DDL

Following the P1-002 convention ("the schema carries structural constraints
only"), the DDL has **no** length or content CHECK on `value` and no key-grammar
CHECK. The 1 MiB limit is a **byte** limit, but `length()` counts characters
not bytes on both backends (and `octet_length()` is PostgreSQL-only), so a DDL
CHECK could not express the DOM-013 byte limit identically on both backends.
`ValidateTranslationKey`, `ValidateTranslationValue` (UTF-8 validity via
`unicode/utf8` plus the 1 MiB byte cap), and `ValidateBulkUpsertBatch` enforce
the rules in the stdlib-only domain package, giving identical behavior on both
backends (ARC-003). Invalid UTF-8 is rejected rather than rewritten; valid
UTF-8 round-trips byte-exactly through TEXT on both backends.

### 3. Missing is the absence of a row; empty string is a present row (DOM-009)

A missing value is represented by the **absence** of a `translation_values`
row; an intentional empty string is a present row with `value = ''`. No
missing-value shell rows are ever stored, and no key rows are created for
empty shells. `GetValue` reports presence as a separate boolean from content,
so a caller can never confuse missing with empty, and no read path substitutes
another locale or environment (no fallback). Key presence is locale-
independent: a key whose values are all missing remains present (the DFF-007
all-null presence case), which is why `translation_values` cascades on
language deletion but `translation_keys` does not.

### 4. Revision semantics (DOM-011)

- **Per-value version** (`translation_values.version`): starts at 1 on insert
  and increments by exactly one on each actual change. Writing bytes identical
  to the stored value is an **actual-change no-op** — version, timestamps, and
  all content revisions stay put — matching the codebase's established
  actual-change rule for display names and reorders. `CompareAndPutValue`
  provides the optimistic-concurrency primitive (base version must match;
  base 0 requires missing) returning `ErrValueVersionConflict`; the 409
  mapping belongs to P2-008.
- **Environment content revision** (`environments.content_revision`, from
  migration 0005): advances by exactly one per atomic content-changing
  operation in that environment, as the last statement of the transaction.
- **Namespace content revision** (`translation_namespace_revisions`): advances
  by exactly one per operation per affected namespace. Rows are created
  **lazily** on the first actual content change in that scope (starting at 1),
  never as pre-created shell rows, so a fresh environment still has zero
  translation rows. The row is kept and bumped (never deleted) while the
  namespace exists, so revisions stay monotonic.
- **Structure revision** (`application_revisions.structure_revision`) is never
  touched by value or key writes — those are content changes, not structure
  changes.

Every mutator's FIRST in-transaction statement is `lockRevisionRowTx` (the
review-round-1 F1 rule), serializing concurrent mutators on one application on
both backends and doubling as the application-existence backstop.

### 5. DOM-013 limits and the decoded-size accounting

- Per value: at most **1 MiB** (1,048,576 bytes) of UTF-8.
- Per atomic bulk upsert: at most **10,000 values** or **32 MiB**
  (33,554,432 bytes) of decoded JSON, whichever is reached first.

The storage-layer decoded-size accounting sums the UTF-8 byte lengths of every
namespace slug, key, locale, and value string in the batch — the decoded
content, not the JSON wire encoding. The HTTP layer additionally bounds the
wire body in P3-005. Duplicate (namespace, key, locale) identities within one
batch are rejected (`ErrInvalidDescriptor`); the same key in two locales or
two namespaces is not a duplicate. Bulk upsert is all-or-nothing, maintains
per-value versions with the actual-change rule, never deletes omitted keys or
values, and creates keys only in existing namespaces.

### 6. Table ownership and cross-file helpers

All SQL against the three translation tables lives in `translations.go`. SQL
against the structure tables stays in their owning files: the translation
store reaches the environment row, the application-owned namespace rows, and
the application-owned language rows only through package-level helpers those
owning files declare (`requireEnvironmentRow`,
`advanceEnvironmentContentRevisionTx`, `environmentContentRevisionRow` in
`environments.go`; `requireNamespaceRow` in `namespaces.go`;
`requireLanguageRow` in `languages.go`). This preserves the P1-006
table-ownership boundary asserted by `TestNoAggregateOrchestration` — the
translation store performs P2-006's assigned DOM-011 scope-revision effects,
not the P2-013 aggregate orchestration that boundary prohibits.
`TestNoAggregateOrchestration` deliberately adds `TranslationStore` to its
exported-method allowlist and the three translation tables to its ownership
map; `TestDeletionNoTranslationAwareCascade` now confines translation-table
references to the P2-006 owner file while keeping the P1-010 structure-only
guarantee.

### 7. Translation-aware storage deletion effects (for later deletion acceptance)

P2-006 owns the storage effects, not the orchestration:

- **DDL cascades:** deleting an environment, namespace, language, or
  application row removes the dependent translation rows via the production
  foreign keys (key presence is locale-independent, so language deletion
  removes values but keeps keys).
- **Environment-local primitives with revision effects:** `DeleteKey` (removes
  presence + all values), `DeleteValue` (value → missing, presence remains),
  each advancing the environment and namespace content revisions once on the
  actual-change path.
- **Single-environment scoped primitives for P7-006 to compose:**
  `DeleteNamespaceContent` and `DeleteLocaleValues` operate within one
  environment with correct revision effects; cross-environment cascade
  orchestration, impact counts, confirmation, and public DELETE activation
  remain P7-006 scope.

The P1-010 deletion fixture (`docs/contract/fixtures/deletion/fixture-ddl-v1.json`)
was regenerated against the current production DDL (it now documents the
translation tables' cascade foreign keys), and its prohibited-tables list no
longer includes the translation tables.

### 8. Coordination decision: migration version 0010 (not 0009)

During this task a concurrent implementing agent landed P2-001's
`0009_idempotency.sql` (idempotency_records, logout_replay_records; ADR-0028)
minutes before this task's translation migration was written. Both had claimed
version 0009, which the migrator rejects as a duplicate version. This task
**yields version 0009** to the earlier P2-001 work and uses **0010** for
`translation_storage`. The two migrations coexist; the migrations conformance
suite and the full domain/conformance test suites pass with both applied on
both backends. Shared files touched by both tasks (`internal/migrations/
migrations.go`, `docs/schema.md`, the deletion fixture) were merged to carry
both features, and the full verification was re-run after merging.

## Review round 2 decisions (performance and test findings)

Round-1 review returned 4 PASS / 2 FAIL (performance, tests). This section
records how each finding was resolved; the plan owner ratified §5 unchanged.

### R2.1 BulkUpsert is set-based (F1, perf M1)

`BulkUpsert` no longer runs ~4 statements per item (40,008 statements and
7.83 s for 10,000 items on PostgreSQL, holding the application-wide writer
lock the whole time). It now runs set-based statements: set-based existence
checks (`requireNamespaceRowsTx`, `requireLanguageRowsTx`), chunked plain
single-column IN reads of the existing key presences and values grouped by
namespace, chunked multi-row INSERTs for new keys and values, a chunked
multi-row `INSERT ... ON CONFLICT DO UPDATE` for changed values, and a
set-based namespace-revision advance. The actual-change no-op detection is
preserved by reading the existing rows under the revision-row lock and
comparing bytes in Go; only differing items are written. Measured: 10,000-item
fresh batch 294 ms on PostgreSQL (was 7.83 s) and 84 ms on SQLite; a
statement-ledger test (`TestTranslationBulkUpsertStatementCount`) bounds any
10,000-item batch at 40 statements.

Two portability constraints shaped the implementation, both verified
empirically on PostgreSQL 17: row-value IN lists (`(a, b) IN ((?, ?), ...)`)
are rejected by PostgreSQL's parser stack-depth limit (SQLSTATE 54001) at
batch scale, so the reads use plain single-column IN lists grouped by
namespace; and bind-parameter limits (SQLite 32766, PostgreSQL 65535) fix the
chunk sizes (2,000 rows), keeping every statement under ~18,000 parameters.

### R2.2 Migration 0011 FK indexes — shape deviation, EXPLAIN-verified (F2, perf M2)

Migration **0011** `translation_fk_indexes` (both backends) adds the three
FK-child supporting indexes the review requested, but with a deliberate shape
deviation: each index leads with the FK child columns its cascade delete
looks up and then continues through every remaining primary-key column
(`translation_keys_app_namespace (application_id, namespace_slug,
environment_slug, translation_key)`, `translation_values_app_locale
(application_id, locale, environment_slug, namespace_slug, translation_key)`,
`translation_namespace_revisions_app_namespace (application_id,
namespace_slug, environment_slug)`). The review's narrower shapes
`(application_id, namespace_slug)` / `(application_id, locale)` were
implemented first and measurably regressed PostgreSQL: the planner prefers a
narrower index over the primary key for full-identity lookups and applies the
remaining identity columns as a Filter, turning every single-key read and
every insert-time FK parent check into a scan of the whole scope
(EXPLAIN-verified; 2,000-row value inserts went from ~20 ms to ~434 ms, and
200 `GetValue` calls from 12 ms to 273 ms). Leading with the FK columns and
continuing through the PK columns serves the cascade prefix lookups and the
full-identity lookups as pure index conditions on both backends. The same
round rebuilt migration 0010's `translation_values_locale` under the same
name with the remaining PK columns appended (its narrow three-column shape
had the same planner hazard); 0010 itself is untouched. Result: 10,000-item
fresh bulk upsert 294 ms on PostgreSQL, 200 `GetValue` calls 12 ms.

### R2.3 No-op writes skip the writer lock (F5, perf M3) — amended by R3.2

The portable lock remains the logical no-op `UPDATE application_revisions`
(SELECT ... FOR UPDATE stays rejected: SQLite has no FOR UPDATE and ARC-003
requires one portable write-statement lock; see environments.go's canonical
documentation, now on `lockApplicationRevisionRowTx` in applications.go). What
changed: pure no-op paths no longer take the lock at all. `PutKey` on a
present key, unconditional `PutValue` with identical bytes, and an all-no-op
`BulkUpsert` batch return after one autocommit pre-check read outside any
transaction — no begin, no lock row rewrite, no dead tuple. (Amended by R3.2:
the pre-check now runs only for batches of at most `preCheckMaxItems` items,
where it is exactly one statement and therefore a single snapshot; larger
all-no-op batches go lock-first.) The early return
is linearizable at the pre-check read (it writes nothing, and the observed row
proves every parent scope exists via the FK cascades). Every path that may
write still takes the lock FIRST and re-reads under it; compare-and-swap
writes and all delete mutators deliberately keep lock-first (the CAS
base-version check and the deletes' scope-classification sentinel precedence
must stay transactional), and the pre-check is skipped for ambient `*sql.Tx`
handles. Verified by statement-ledger tests (`TestTranslationNoOpSkipsWriterLock`).

### R2.4 Lock extraction and error-text convention (quality minor 1)

The four divergent `lockRevisionRowTx` copies (environments, namespaces,
languages, translations) are extracted to one package-level
`lockApplicationRevisionRowTx` in applications.go (the owning file of
`application_revisions`), with the canonical lock documentation. The
application-existence error text convention is unified on
`"%w: application %q"` (the previous copies diverged between
`application %q` and `id %q`).

### R2.5 Read paths are skip-check (perf m1)

`GetValue`, `GetKey`, `ListKeys`, `ListValues`, and
`ListEnvironmentKeyInputs` read their rows FIRST and run the scope-existence
checks only on a miss (a present row proves every parent scope exists via the
FK cascades). The common hit case costs one round trip instead of five; the
miss case keeps the deterministic sentinel order (application, environment,
namespace, locale).

### R2.6 Test coverage added (F3, F4, tests m1-m7)

- `ListValues` (was 0% coverage): ASCII key-then-locale sort, missing values
  absent, empty string present, empty namespace, sentinel classification —
  domain (`TestTranslationListValues`) and conformance
  (`list_values_semantics`) cases on both backends.
- BulkUpsert update-existing-value path (was untested): different bytes
  increment the version, count in Changed, preserve created_at, and advance
  environment + namespace revisions once per batch — domain
  (`TestTranslationBulkUpsertUpdatePath`) and conformance
  (`bulk_upsert_update_path`).
- DeleteValue missing-key sentinel; negative base version (new
  `ErrInvalidBaseVersion` sentinel — a malformed request, distinct from the
  `ErrValueVersionConflict` stale-write race and from
  `ErrInvalidDescriptor`); NFC vs NFD byte-distinctness (no Unicode
  normalization); exact 32 MiB decoded store-level accept plus one-byte-over
  atomic rejection; namespace-revision advances asserted on every delete
  primitive; duplicate "a b" grammar vector removed;
  `TestBulkUpsertBatchValidation` renamed `TestTranslationBulkUpsertBatchValidation`.
- New `translations_benchmark_test.go` (perf m2): 10K fresh/mixed/no-op bulk
  upserts, PutValue, no-op PutValue, GetValue, ListValues on both backends.
- New statement-ledger tests (counting Rebinder) bound the set-based statement
  budgets and prove the no-op lock avoidance.

### R2.7 Smaller code-quality fixes

`ContentRevision` renamed `EnvironmentContentRevision` (distinct from
`NamespaceContentRevision`); `updateValueTx`'s vanished-row case reclassified
from `ErrTranslationKeyNotFound` to a storage-integrity error (the key row
still exists — the VALUE row vanished, which the lock makes impossible absent
corruption); validation errors uniformly wrapped `"<op> <field>: %w"`; the
operation timestamp is captured once before the transaction in every mutator;
the exported-but-unused `ValidTranslationKey` removed; stale
"translation tables do not exist" comments corrected in five files;
`server.pid`/`*.pid` added to .gitignore; the DOM-007/008 write-boundary
invariant (mutators validate, reads trust stored rows) documented in the
translations.go header; the DeleteValue missing-key asymmetry (PutValue
creates keys, DeleteValue requires presence) documented as intended semantics.

### R2.8 Considered and declined (with rationale)

- `GetValue` signature change to `*TranslationValue` or a Present field
  (UX M1/M2): declined — the `(value, present, error)` return is the Go
  comma-ok idiom, and the key-absent vs value-absent distinction (UX M2) is
  available by composing `GetKey` (documented on `GetValue`); changing the
  signature would churn ~40 call sites for cosmetic gain.
- Unifying the four bool meanings and the delete-family signatures
  (UX M3/M4): declined — each bool is operation-specific (created / present /
  removed) and each delete signature matches its semantics (missing key is an
  error; missing value under a present key is a no-op; scoped deletes report
  counts); all are documented on their methods.
- Bulk conflict-detection variant and per-item versions in
  `BulkUpsertResult` (UX M7): deferred to P2-008, when the HTTP optimistic-
  concurrency semantics are defined; the store already computes every
  post-write version in Go, so the data is available.
- Verb naming divergence (UX M8): declared intentional — `Put*` denotes the
  idempotent upsert DOM-008 describes ("supply a value"); the sibling stores
  have no upsert primitive to diverge from.
- Per-row timestamp parsing on scan (perf m3): accepted as-is and deferred —
  the measured read paths are round-trip-bound (GetValue 73 µs/op on
  PostgreSQL), so per-row parsing is not the bottleneck and optimizing it
  would not move the measured numbers; revisit only if a profiling run shows
  scan CPU overtaking round trips.
- SELECT ... FOR UPDATE instead of the no-op UPDATE lock: re-confirmed
  rejected (round-1 decision; SQLite has no FOR UPDATE, ARC-003 portability).

## Review round 3 decisions (performance and quality findings)

### R3.1 Bulk read paths chunk globally by item count (MAJOR-A, perf N1)

`readExistingKeySetTx` and `readExistingValueMapTx` no longer loop per
(namespace, chunk). Both flatten the batch's identities — (namespace, key)
pairs and (namespace, key, locale) triples — into ONE global list, chunk it at
`bulkReadChunk` (2,000), and answer each chunk with a single
`JOIN (VALUES ...)` statement against `translation_keys` /
`translation_values`. Statement count therefore scales with the total item
count, not with the distinct namespace count: 10,000 items across 500
namespaces cost ~27 statements where the round-2 per-namespace reads needed
1,517.

The VALUES-list join was verified portable on both backends before adoption
(default column names `column1..columnN` work identically on SQLite and
PostgreSQL; a 2,000-row VALUES join plans as a Hash Join over an index-only
scan on PostgreSQL, ~2.3 ms, and ~1.5 ms on SQLite). The row-value
`IN ((?, ?), ...)` alternative was rejected: PostgreSQL's parser stack-depth
limit (SQLSTATE 54001) was previously hit at scale.

Round-3 verification then caught a planner trap the portability probe could
not see (it ran against empty tables): on a POPULATED table SQLite plans a
plain `JOIN (VALUES ...)` with the translation table as the OUTER loop —
scanning the whole (application, environment) scope once per VALUES row,
measured 6.5 s vs 12 ms per 10K identities, a 75x regression against the
round-2 per-namespace reads (84 ms). The fix makes the VALUES list the outer
loop explicitly — `FROM (VALUES ...) b CROSS JOIN translation_values t WHERE
<all identity conditions>` — which SQLite may not reorder (full-primary-key
probe per VALUES row) and which PostgreSQL plans as the identical hash join
(measured 1.41 ms vs 1.46 ms per 2K-row chunk, same rows returned). Both read
helpers use this shape; the lesson is recorded on the functions themselves.

The value read joins on the full (namespace, key, locale) triple, so it reads
EXACTLY the batch's identities — the round-2 over-read of other locales of
touched keys (perf N3) is gone. The byte comparison stays in Go: SQL TEXT
equality follows the column collation, which the DOM-008 exact-bytes rule must
not depend on.

### R3.2 The all-no-op pre-check is one statement or absent (MAJOR-B, quality M1)

The round-2 pre-check ran on the pool handle and issued one autocommit SELECT
per (namespace, chunk) — each its own snapshot — so a concurrent commit between
two reads could make it report all-unchanged for a state that never existed at
any instant, silently dropping the caller's write. Two fixes were considered:

- One REPEATABLE READ READ ONLY transaction for the pre-check (single
  snapshot, keeps the fast path for every batch size).
- Narrow the pre-check to batches of at most `preCheckMaxItems`
  (= `bulkReadChunk` = 2,000) items, where `readExistingValueMapTx` issues
  EXACTLY ONE statement — a single statement is already a single snapshot on
  both backends — and skip it entirely for larger batches, which go straight
  to the lock-first path.

The cap was adopted: it is simpler, keeps the common small-batch fast path
lock-free, and removes the multi-snapshot anomaly by construction rather than
by isolation-level configuration. Documented tradeoffs: an all-no-op re-run
larger than 2,000 items now pays the writer lock (it did not before), and a
writing batch of at most 2,000 items pays one extra read statement (perf N2);
compare-and-swap writes never pay the pre-check at all.
`TestTranslationBulkUpsertPrecheckSingleSnapshot` proves both the structural
property (exactly one pre-check statement for a multi-namespace no-op batch;
none for an oversized batch) and the behavioral one (a gate that blocks the
pre-check at the inter-statement gap can never fire on the fixed code, and the
caller's write lands).

### R3.3 Minor fixes

- Clock capture unified (quality m1): every mutator captures `now()` after
  its pre-check, so the timestamp reflects the write decision point.
- Statement-budget comment arithmetic corrected (quality m2): the 10K
  single-namespace ledger is 27 statements (lock 1 + environment 1 +
  namespaces 1 + locales 1 + key read 5 + value read 5 + key insert 5 +
  value insert 5 + environment revision 1 + namespace revision read 1 +
  namespace revision upsert 1), asserted against a budget of 40.
- Magic `2_000` chunk sizes in `namespaces.go` and `languages.go` now use the
  named `bulkReadChunk` constant (quality m3).
- `EnvironmentContentRevision` validation-wrap prefix uses the full operation
  name (ux minor 1); `ErrInvalidBaseVersion` carries the operation context
  (ux nit 5).
- Tests added: read-path sentinel classification for GetKey/ListKeys/GetValue
  (tests minor 1-3), the updateValueTx vanished-row defensive path (tests
  minor 4), and the empty-batch BulkUpsert (coherence minor 3).

### R3.4 Verification-process lesson: concurrency regression tests must be deadlock-proof

The first version of the MAJOR-B gate test deadlocked the package during
verification: it shared the previous part's application and seeded through the
gated store, so a seed collapsed into an actual-change no-op that never took
the revision-row lock; the gate's lock-seen flag stayed false and the gate
fired during seeding — before the writer goroutine that would release it
existed. The fixed test gives the behavioral part its own application, seeds
through an ungated store, arms the gate only around the call under test, and
bounds the gate's wait with a timeout so a mis-fire fails the test instead of
hanging the suite. Any test that blocks a statement mid-flight must hold these
four properties by construction.

### R3.5 Final cleanup (post-R3 review minors)

- The 10K all-no-op benchmark comment now describes the lock-first path it
  actually measures (a 10K batch exceeds `preCheckMaxItems`, so the pre-check
  is skipped), and `BenchmarkTranslationBulkUpsert2KNoOp` was added for the
  ≤`preCheckMaxItems` single-statement pre-check fast path (measured ~5 ms vs
  ~38 ms for the oversized lock-first re-run, both backends).
- The exact `preCheckMaxItems` boundary is pinned by test: a 2,000-item
  all-no-op batch across two namespaces issues exactly one pre-check statement
  and takes no lock (the cap is inclusive).
- `advanceNamespaceContentRevisionsTx` deduplicates its input defensively: a
  duplicate namespace inside one write chunk would make PostgreSQL reject the
  multi-row `INSERT ... ON CONFLICT DO UPDATE` ("cannot affect row a second
  time"). Both call sites dedup at the source today (map key set,
  `SELECT DISTINCT`); `TestTranslationAdvanceNamespaceRevisionsDedup` guards
  the helper's own precondition against future callers.
- §R2.3 carries an "(amended by R3.2)" marker for the pre-check cap.

## Consequences

- Later tasks (P2-007 CRUD/filters, P2-008 optimistic writes, P3-001 snapshot
  reads, P3-005 bulk upsert, P4-* diff/copy/replace, P6-* auto-translation,
  P7-006 deletion acceptance) build on the `TranslationStore` primitives and
  the DOM-011 revision model defined here; they must not redefine key grammar,
  value semantics, or revision allocation.
- The actual-change no-op rule means a rewrite of identical bytes is not an
  edit: it moves no version and no content revision. Clients that need to
  detect "someone rewrote the same text" cannot do so from revisions; this is
  the intended DOM-008 exact-equality semantic.
- Namespace and language deletion move translation rows at the storage level
  via foreign keys, but the associated content-revision orchestration across
  environments is composed by P7-006 from the single-environment primitives
  here.

## Verification

- `make conformance SUITE=translation_semantics` — 18 cases on both SQLite and
  PostgreSQL against the current production migrations: key grammar boundaries,
  environment-local presence, exact UTF-8 values, missing/empty with no
  fallback, value versions, scope revisions, value size limit, bulk upsert
  limits, atomicity and update path, list-values semantics, key/value/scoped
  deletion storage effects, structure cascade storage effects,
  cross-application isolation, projection integration, and mutation atomicity.
- `make test` (internal/domain): pure grammar/limit goldens
  (`TestTranslationKeyGrammar`, `TestTranslationValueValidation`,
  `TestTranslationBulkUpsertBatchValidation`), dual-backend store behavior
  (`translations_test.go`), round-2 regression tests
  (`translations_review2_test.go`: ListValues semantics, bulk update path,
  statement budgets, no-op lock avoidance, DeleteValue sentinels, negative
  base version, NFC/NFD distinctness, exact 32 MiB store boundary, delete
  revision effects), benchmarks (`translations_benchmark_test.go`), and
  barrier-synchronized concurrency discipline
  (`translations_concurrency_test.go`: compare-and-swap races, independent
  values, same-value unconditional writes, concurrent key creation).
- Round-2 performance evidence (3-iteration benchmarks, both backends):
  10,000-item fresh bulk upsert 84 ms SQLite / 294 ms PostgreSQL (round-1
  row-by-row: 7.83 s PostgreSQL); mixed 53 ms / 120 ms; all-no-op re-run
  21 ms / 36 ms; `GetValue` 24 µs / 73 µs; no-op `PutValue` 22 µs / 90 µs
  (pre-check read only, no transaction).
- `make conformance SUITE=migrations` and the pre-existing domain/conformance
  suites re-run to confirm no regression from the new migration and the
  updated absence assertions.
- Round-3 statement budgets (statement ledger via `countingRebinder`, both
  backends): 10K single-namespace fresh bulk upsert within the 40-statement
  budget (ledger 27); 10K items across 500 namespaces within the 100-statement
  budget (ledger ~27) where the round-2 per-namespace reads needed 1,517; a
  small (≤2,000-item) multi-namespace all-no-op re-run issues EXACTLY ONE
  pre-check statement and takes no lock; an oversized all-no-op re-run skips
  the pre-check entirely (first statement is the revision-row lock).
- Round-3 performance evidence (3-iteration benchmarks, both backends): 10K
  fresh bulk upsert 90 ms SQLite / 274 ms PostgreSQL; mixed 52 ms / 127 ms;
  all-no-op re-run 36 ms / 40 ms; 10K items across 500 namespaces 79 ms /
  230 ms. Round-3 verification initially measured a 75x SQLite regression
  (6.35 s) from a VALUES-JOIN planner inversion on populated tables; the
  CROSS JOIN outer-loop shape (R3.1) restored SQLite to round-2 levels with
  PostgreSQL plan-identical.
- Round-3 regression tests (`translations_review2_test.go`):
  `TestTranslationBulkUpsertManyNamespacesStatementCount`,
  `TestTranslationBulkUpsertPrecheckSingleSnapshot` (structural one-statement
  proof plus the behavioral no-gap gate), `TestTranslationReadPathSentinels`,
  `TestTranslationUpdateValueTxDefensivePath`, and
  `TestTranslationBulkUpsertEmptyBatch`, each on both backends.
