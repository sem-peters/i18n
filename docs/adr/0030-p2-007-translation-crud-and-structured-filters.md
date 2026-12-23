# ADR 0030: P2-007 translation CRUD and structured filters

- **Status:** Decided (P2-007 implementing agent); plan-owner ratification pending.
- **Date:** 2026-12-22
- **Requirements:** DOM-007, DOM-010, DOM-012, API-008
- **Tasks/Evidence:** P2-007. Task reference only; no requirement is marked complete. API-008 (contributions; completion remains with P9-009 traceability). Case-level evidence also tags DOM-008, DOM-009, DOM-011, AUTH-003, OPS-004.

## Context

P2-007 must deliver the authorization- and idempotency-aware translation
application service directly above the P2-006 storage primitives
(`domain.TranslationStore`) and the P2-001 primitives (`authz.Engine`,
`idempotency.Service`): environment-local create/read/update/delete, the
DOM-012 structured filters with deterministic cursor pagination, the
integrated translation-aware **environment-local** DELETE acceptance, and
API-008 on every public mutation. ADR-0002 controls module boundaries;
ADR-0028 defines the authorization engine and the shared idempotency
primitive; ADR-0029 defines the storage semantics this task builds on (and
must not redefine). P2-009 (canonical REST endpoints), P2-008 (optimistic
single-value writes), P2-012 (durable operation-level mutation auditing), and
P7-006 (application/environment/namespace/language cascade activation) are
explicitly **not** this task.

## Decisions

### 1. Package layout: a new `internal/translations` service package

The service lives in a new **`internal/translations`** package, not in
`internal/domain`. ADR-0002 restricts `internal/domain` to the standard
library, so the domain package cannot import `authz`/`idempotency`/`canonical`;
the composition of storage + authorization + idempotency + audit therefore
requires a separate service-layer package. `internal/translations` imports
`internal/domain`, `internal/authz`, `internal/idempotency`,
`internal/canonical`, and the driver-neutral `internal/storage/contract`. It
imports no concrete adapter and no HTTP package, and the architecture
import-graph test (`tests/architecture`) passes with the new edges. The
dependency is acyclic: none of its imports import it back.

The service is constructed by dependency injection (`NewService`) from the
pool handle (`domain.DB`), the backend rebinder, the application/language/
namespace stores, the authz engine, the idempotency service, and the domain
store options (clock, ID generator) reused when a mutation builds a
transaction-bound store. This mirrors how the conformance fixtures and the
future `cmd/server` composition root wire the stack.

### 2. Commands carry the public application slug; the service resolves the ID

Every command and read takes the **application slug** (the public, URL-facing
identity per DOM-002) and the service resolves it to the internal application
ID through `ApplicationStore.BySlug` before any domain or authorization call.
The domain stores and the authz engine key on the ID; the API-008 idempotency
scope uses `application:<slug>`. Slug-based commands keep the service API
aligned with the public contract and let the idempotency scope use the stable,
immutable slug directly. Resolution is read-through (no cache); a missing
application maps to 404 `application_not_found`.

### 3. Mutation processing order and the result-versus-error model

Every public mutation (`PutKey`, `PutValue`, `DeleteKey`, `DeleteValue`)
runs through a shared `runMutation` helper in four stages. Stages 1–2 are the
service's own front-order contract (hardened in round-1 F1 so the error
contract is grant-independent); stage 3 is where the service meets ADR-0011;
stage 4 is the atomic commit. (Round-2 spec minor 4: an earlier wording cited
"ADR-0011 section 3" for the whole sequence, which was imprecise — ADR-0011 §3
orders transport authn/authz before idempotency-envelope validation, a
different concern than domain input validation.)

1. **Validate** input (slugs, DOM-007 key grammar, DOM-008 UTF-8 value,
   locale) — a rejection is a 400 `*Error`, before the primitive. This is
   domain input validation, distinct from ADR-0011 §3 step 2's idempotency-
   envelope validation (ULID syntax, canonical-request schema, payload hash).
2. **Resolve** the application slug — 404 `*Error` before the primitive.
3. **Authorize** through the engine (`content.write` at the target
   environment/namespace scope) — a default-deny is a 403 `*Error` before the
   primitive. This is the stage that follows ADR-0011 §3 step 1: current scope
   authorization is enforced BEFORE the idempotency primitive processes the
   request, so authorization runs on **every** call, a revocation denies a
   replay immediately, and authorization failures are never recorded as
   idempotency outcomes.
4. **Execute** through `idempotency.Service.DoTx`, so the domain mutation
   (on a transaction-bound `TranslationStore` using the domain
   ambient-transaction pattern) and the completed idempotency record commit in
   **one** transaction (ADR-0011 §3 step 5 and §4: the completed status and
   bounded non-secret summary persist atomically with the database mutation).

The service mirrors the primitive's own result contract (the same convention
`internal/identity`'s logout handler follows in `writeMutationResult`):

- A **recorded outcome** — a success OR a known domain failure such as
  deleting a missing key — is returned as a `MutationResult` carrying the
  original `Status`, the bounded non-secret `Summary`, the machine-readable
  `Code`, and the `Replayed` flag, with a **nil** error. A recorded
  known-failure is a completed, replayable outcome: a retry replays it rather
  than re-executing. The domain result fields (`Key`, `Value`, `Created`,
  `Removed`) are populated only on a committed first execution and are zero on
  replay by design.
- A call **rejected before execution** — validation, resolution,
  authorization, or an idempotency primitive rejection (409
  `idempotency_payload_mismatch`, 410 `idempotency_key_expired`, 400
  invalid key, 503 recovery/wait-timeout) — returns a nil result and a non-nil
  `*Error` (HTTP status + stable code, ADR-0026), and is never recorded as a
  domain outcome.

Inside the `DoTx` handler, expected business-rule sentinels (the domain
not-found/invalid sentinels) are returned as **known-failure outcomes**
(`Status >= 400` with `Failure` metadata) so they are recorded and replayed;
infrastructure failures return a non-nil error so the transaction rolls back
and follows idempotency recovery (`recovery_required`) instead of being
recorded. This distinction is what keeps a missing-key delete a replayable 404
rather than a spurious 503.

### 4. API-008 payload identity

Each mutation builds the ADR-0011 canonical payload hash with
`idempotency.HashEnvelope` over:

- **Operation**: a camelCase OpenAPI operationId matching the API-008 scope
  grammar `^[a-z][A-Za-z0-9]*$` — `putTranslationKey`, `putTranslationValue`,
  `deleteTranslationKey`, `deleteTranslationValue`. (Dotted names are
  rejected by the primitive's operation pattern.)
- **ApplicationScope**: `application:<slug>`.
- **Target**: the method (PUT/DELETE), a `/v1/...` route template, and the
  decoded path parameters (application, environment, namespace, key, locale).
- **Body**: for value writes, the canonical-JSON hash of `{"value":...}` so
  the hash changes when the value bytes change (a reused key with a different
  value is a 409, never a silent rewrite); for key-only and delete mutations,
  the no-body representation.

The route templates (`.../keys/{key}`, `.../keys/{key}/values/{locale}`) fix
the payload-hash identity now; the exact public paths are confirmed when
P2-009 publishes the endpoints. Because the hash covers the full target and
body, the same ULID key with a different cell or value is a 409 payload
mismatch, and the same key with the same payload replays the original result.

### 5. Structured search only (DOM-012): `ListCells`

`ListCells` returns the environment's translation **grid** — one cell per
(namespace, key, locale) — with environment, namespace, locale, missing/empty
state, exact-key, and key-prefix filters and deterministic cursor pagination.
There is no arbitrary value substring or full-text search in v1.

- **Cell model / missing synthesis (DOM-009):** the grid is the cross product
  of the environment-local key presences and the application's ordered
  locales. A cell with no `translation_values` row is **missing**
  (`Present=false`); a present empty string is a distinct, intentional cell.
  Missing cells are synthesized at read time, never stored as shell rows, and
  no read path falls back across locales or environments.
- **Deterministic ordering:** cells are ordered by (namespace, key, locale),
  each ascending ASCII byte order — a total order (the triple is unique per
  cell) — computed **in Go** so both backends return byte-identical pages
  regardless of storage collation (the same read-then-sort convention the
  P2-006 `ListKeys`/`ListValues` methods establish). ASCII order is stable
  under locale reordering, which keeps keyset pagination robust; the
  application display order of locales is a presentation concern for
  P2-009/P2-010, not the search ordering.
- **Cursor pagination:** the cursor is an opaque base64url token encoding the
  last returned (namespace, key, locale) triple; the next page returns cells
  strictly greater than it (keyset pagination). Because the ordering is total,
  pagination under concurrent insertion neither duplicates nor skips an
  already-returned cell. A malformed cursor is a 400, never a silent restart.
- **Fail-closed authorization:** a namespace filter authorizes `content.read`
  at that namespace scope; a whole-environment search authorizes at
  whole-environment scope (a namespace-scoped grant never satisfies it,
  AUTH-009). `KeyExact` and `KeyPrefix` are mutually exclusive; the
  prefix grammar allows a trailing separator (a prefix is a leading substring,
  not a complete key) and is matched with `strings.HasPrefix` (never SQL
  `LIKE`, whose `_`/`%` wildcards are valid key characters).
- **Filter-target existence (round-1 coherence-M2):** a filter naming a
  nonexistent environment, namespace, or locale is a **404** carrying that
  target's own sentinel (`environment_not_found` / `namespace_not_found` /
  `language_not_found`), checked in the domain's deterministic
  environment → namespace → locale order. This is uniform across all three
  targets and consistent with the `GetKey`/`GetValue` read paths. (Round 1
  found the original behavior inconsistent — environment→404 via the store but
  namespace/locale→empty page — and unified it on 404; an empty page remains
  the result for a *valid* filter that simply matches no cells.)
- **Consistency:** content reads (keys and values) run inside one read-only
  **repeatable-read** snapshot transaction (round-1 F3: the isolation level is
  explicit — `sql.LevelRepeatableRead` — so PostgreSQL's default
  read-committed cannot give each statement a fresh snapshot; SQLite WAL
  already pinned one) so a page's missing/empty determination rests on a
  single consistent content state; structure reads (ordered locales,
  namespaces) are read through on the pool, fresh per call. The service
  composes the P2-006 `ListKeys`/`ListValues` primitives per selected
  namespace and adds **no SQL against the translation tables**, preserving the
  domain package's table-ownership boundary (ADR-0029 section 6).

**Documented scalability path (deferred, currently unscheduled — not a correctness gap):**
the current implementation reads the selected scope's keys/values and builds
the grid in Go per call, which is correct and deterministic but O(cells) per
page (round-1 F5 measured ~69 ms/page at 40k cells, with a deep page costing
the same as the first) and issues per-namespace `ListKeys`/`ListValues`
round-trips. Round 1 applied the cheap win — the cursor skip is a
`sort.Search` binary search rather than a linear scan — and explicitly
**defers** the structural fix, which is currently **unscheduled**: no task owns
it yet, and a plan owner must assign one (round-2 spec/perf minor 2: an earlier
wording cited a non-existent "scheduled P3-* task" — a phantom owner). The fix
is to push the
cursor/limit into SQL keyset predicates and compose the cross-namespace key
inputs set-based (one query for all namespaces, e.g. via
`ListEnvironmentKeyInputs`) instead of per-namespace `ListKeys`/`ListValues`.
That future task owns the sustained-load benchmark evidence (P0-005); it is not a
requirement of this correctness task.

### 6. Audit as a contract port (durable auditing is P2-012)

The service defines the `translation.*` audit action contracts
(`translation.key.created`, `translation.key.deleted`,
`translation.value.written`, `translation.value.deleted`) and emits them
through an **`AuditRecorder` port**, following the identity package's P1-003
pattern (`internal/identity/audit.go`). The service never imports
`internal/audit`; the dependency runs one-directionally from `audit` to this
package, exactly like `audit/identity.go`. Audit events carry only non-secret
identifiers and bounded counts (actor, scope slugs, key, locale, content
revision, change counts, idempotency key) — never value content. Events are
emitted **only after a committed first execution**; replays and known-failure
outcomes never re-emit. Durable emission through the P1-005 `AuditAppender`
(operation-level mutation auditing with actor/scope/revision/change counts) is
**P2-012** scope, and the audit package's bridge to this port is wired there.
The conformance suite proves audit evidence with a recording implementation.

**Per-operation emission policy.** An event is emitted only when the mutation
changed state, using the change signal the P2-006 store exposes: `PutKey` emits
`translation.key.created` only when `created` is true, `DeleteValue` emits
`translation.value.deleted` only when `removed` is true, and `DeleteKey` emits
`translation.key.deleted` on success (a missing key is a recorded 404 with no
event). `PutValue` is the one operation for which the store exposes no
actual-change signal, and ADR-0029 forbids redefining that API while a
service-level pre-read would not hold the revision-row lock (so it could be
stale); `translation.value.written` therefore records that a value-write
operation completed for the cell together with the resulting per-value version
and content revision — accurate for a no-op write too, whose revision simply
does not move. Suppressing no-op value-write events is deferred to P2-012,
which owns operation-level mutation auditing and can wire it at the store
level.

### 7. Scope boundaries (what this task deliberately does not do)

- **No cascade activation.** Application/environment/namespace/language
  cascade deletion remains P7-006. Only the environment-local key DELETE
  (DOM-010: "key deletion is environment-local") is activated here, built on
  the P2-006 `DeleteKey`/`DeleteValue` storage primitives.
- **No HTTP endpoints.** The canonical REST routes that mount this service are
  P2-009; this package exposes a Go service API only.
- **No optimistic-concurrency 409 mapping.** `CompareAndPutValue` /
  base-version writes are P2-008; this task uses unconditional `PutValue`.
- **No durable mutation auditing.** See decision 6 (P2-012).
- **No fine-grained list filtering.** "Lists filter authorized items" is
  P2-005; this task authorizes the exact requested scope (fail-closed).

## Round-1 review (2026-12-22): findings and resolutions

Round 1 returned 2 PASS / 4 FAIL. Every major finding was fixed; the fixes and
the explicit deferrals are recorded here.

### Majors

- **F1 — Read paths authorized before validating (grant-dependent error
  contract).** `GetKey`/`GetValue` now validate slugs/key/locale at the top,
  exactly as the mutations and `ListCells` do, so the order is uniformly
  validate → resolve → authorize (ADR-0011 §3). Previously a malformed
  environment slug returned 400 for an app-scope grantee but 403 for an
  env-scope-only grantee; it now returns 400 regardless of grants.
- **F2 — Latent atomicity trap in `fail()`.** `fail()` converts known domain
  errors into recorded known-failure outcomes with a nil error, which lets the
  ambient `DoTx` transaction **commit**; the "no domain writes" invariant was
  enforced only by comment. Fixed by (a) dropping the `ErrValueVersionConflict`
  mapping from `classifyDomainError` (it now falls through to 500/known=false →
  rollback) because domain `putValue`'s CAS branch can return it *after*
  `ensureKeyTx` inserted a key-presence row — routing it through `fail()` would
  commit that insert while recording a 409; the constant is reserved for
  P2-008, which will wire a write-free conflict path; (b) documenting the
  write-free invariant on `fail()`; (c) re-auditing every `fail()` call site as
  write-free.
- **F3 — Single-snapshot claim false on PostgreSQL.** `readCells` now begins
  its read-only transaction with an explicit `sql.LevelRepeatableRead`
  isolation level (previously the PG default read-committed gave each statement
  a fresh snapshot, contradicted by a concurrent committed write mid-transaction).
  Verified on both backends.
- **F4 — Idempotency verified for only 1 of 4 mutations.** Added
  replay/payload-mismatch-409/expiry-410 conformance cases for `PutKey`,
  `DeleteKey`, and `DeleteValue`; no-op-semantics cases (`PutKey`
  already-present, `DeleteValue` already-missing); a service-level
  scope-isolation case (one ULID reused across a different subject, operation,
  and application is an independent execution — never a replay or 409); and an
  api-key-subject default-deny case (coherence-M6).
- **F5 — O(G) pagination + N+1 per namespace.** Cheap win applied now:
  `sort.Search` binary search for the cursor skip (was linear). The structural
  fix (SQL keyset pushdown + set-based cross-namespace key inputs) is explicitly
  deferred and currently **unscheduled** — see decision 5.

### Minors (selected)

- **ux-m1:** empty page normalized to a non-nil empty slice (no `[]`/`null`
  inconsistency). **ux-m2:** `CellFilter` doc corrected (EnvironmentSlug
  required). **ux-m4:** added `MutationResult.Err()` convenience. **ux-m5:**
  `CellStatePresent` renamed `CellStateNonEmpty` (wire value `nonempty`) to stop
  overloading "present". **ux-m6/quality-m4:** the cursor now carries a
  query fingerprint (application + filter) and a cursor presented against a
  different query is a 400. **ux-m7:** the key-prefix validation error reports
  the offending prefix and the grammar. **ux-m8:** `NewService` takes a `Config`
  struct instead of eight positional parameters.
- **quality-m3/coherence-M3:** removed the `DeleteKey` impact pre-count (read
  before the revision lock → stale-able and O(namespace)); the audit event now
  records the lock-held post-delete content revision. The authoritative DOM-010
  impact count is P7-006 scope.
- **quality-m5:** the `internal/translations` layering claims are now
  CI-enforced in `tests/architecture/import_graph_test.go` (driver/adapter
  neutrality, no HTTP/jobs/realtime, no reverse `internal/audit` dependency)
  with a direct `TestProhibitedEdge_TranslationsLayering` unit test.
- **coherence-M2:** filter-target existence unified on 404 (see decision 5).
- **tests-m2/m4/m5/m7:** `pagination_under_concurrent_insertion` now inserts
  from a separate goroutine genuinely concurrent with page fetches;
  `list_cells_edge_cases` pins limit boundaries, exact-key across the full grid,
  nonexistent-locale 404, cursor/fingerprint binding, and structure
  read-through freshness; `put_value_noop_audit` pins the documented no-op
  audit behavior (decision 6).

### Explicit deferrals (owner noted; F5 unscheduled)

- **F5 structural pagination** (SQL keyset pushdown, set-based key inputs) →
  **unscheduled** — no task owns it yet; a plan owner must assign one
  (decision 5).
- **quality-m2 — application-existence disclosure before authorization.**
  `resolveApplication` runs before `authorize` because the engine keys on the
  internal application ID, so a missing application is 404 before the 403
  check. This is inherent to the resolve-then-authorize order; anti-enumeration
  (uniform 404/403 shaping) is **P2-005** scope (fail-closed HTTP
  request-scope middleware), not this service task.
- **ux-m3 — three scope-identity conventions / read-request structs.** The
  `GetKey`/`GetValue` positional-slug reads are retained; introducing
  read-request structs is high-churn across ~25 call sites for no behavioral
  gain and is deferred to the P2-009 HTTP layer, which will define the public
  request shapes.
- **PutValue no-op audit suppression** → **P2-012** (decision 6).

## Consequences

- Later tasks build on this service without redefining key grammar, value
  semantics, revision allocation, or the idempotency contract: P2-008 adds
  base-version writes, P2-009 mounts the HTTP endpoints, P2-012 wires the
  durable audit bridge, P3-005 adds bulk upsert, and P7-006 composes the
  cascade orchestration from the P2-006 single-environment primitives.
- The result-versus-error model means the future HTTP layer renders a recorded
  outcome (success or known-failure) from `MutationResult.Status`/`Summary`
  and a pre-execution rejection from `*Error.Status`/`Code` — the same split
  the logout handler already implements.
- The audit contract port keeps P2-007 from claiming P2-012's durable-auditing
  scope while still producing testable audit evidence now.

## Verification

- `make conformance SUITE=translation_crud_filters` — 23 cases on both SQLite
  and PostgreSQL against the current production migrations:
  `crud_lifecycle`, `environment_locality`, `exact_key_filter`,
  `key_prefix_filter`, `namespace_locale_filters`,
  `missing_empty_state_filters`, `cursor_pagination_deterministic`,
  `pagination_under_concurrent_insertion`, `list_cells_edge_cases`,
  `put_value_noop_audit`, `mutation_replay`, `mutation_concurrent_replay`,
  `mutation_payload_mismatch_409`, `mutation_expiry_410`,
  `mutation_put_key_idempotency`, `mutation_delete_key_idempotency`,
  `mutation_delete_value_idempotency`, `mutation_idempotency_scope_isolation`,
  `api_key_subject_default_deny`, `mutation_authorization`,
  `read_path_validation_ordering`, `environment_local_delete_integrated`,
  `delete_authorization_and_audit`.
  The suite runs through the `cmd/conformance` adapter and writes the common
  verification envelope (wrapper: `scripts/conformance/translation_crud_filters.sh`;
  registered in `conformance.SuiteManifest`).
- `make test` (`internal/translations`): pure-logic units (cursor codec,
  malformed-cursor rejection, cell-state validity and matching, key
  exact/prefix matching, total-order comparison, domain-error
  classification, closed-set canonical summary rendering, constructor and
  actor validation, prefix grammar) plus a dual-backend integration test
  (`TestServiceEndToEnd`) over the real adapters and production migrations.
- `go build ./...`, `go vet ./...`, `gofmt -l` on changed files, `go test
  ./... -p 1` (including `tests/architecture` import-graph enforcement — now
  with explicit `internal/translations` layering rules — and all pre-existing
  suites), and `go test -race ./internal/translations/ -p 1` pass.
