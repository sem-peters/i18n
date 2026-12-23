# ADR 0032: P2-008 optimistic single-value writes

- **Status:** Decided (P2-008 implementing agent); plan-owner ratification pending.
- **Date:** 2026-12-22
- **Requirements:** RT-001, DOM-011, API-008
- **Tasks/Evidence:** P2-008. Task reference only; no requirement is marked complete. API-008 (contributions; completion remains with P9-009 traceability).

## Context

P2-008 must deliver optimistic single-value writes on the P2-007 translation
service: base-value versions that detect same-value races with a 409 while
independent keys and locales commit independently (RT-001, DOM-011), wired
through the shared API-008 idempotency primitive so that the completed-record
lookup precedes the stale value-revision rejection (own-commit retries replay
without rewriting), payload mismatch returns 409, and expired keys return 410.

The P2-007 round-2 review (recorded in ADR-0030, round-1 F2) left an explicit
precondition for this task: `classifyDomainError` deliberately did **not** map
`domain.ErrValueVersionConflict` to a recorded known-failure outcome, because
the P2-006 domain `putValue` ran `ensureKeyTx` — the one statement that can
INSERT a key-presence row — **before** the compare-and-swap base-version
check. A recorded known-failure outcome returns a nil handler error, so the
ambient `DoTx` transaction **commits**; recording a conflict that was raised
after `ensureKeyTx` inserted a key row would commit that insert alongside a
409. The review reserved the `CodeValueVersionConflict` constant for P2-008
and required that any CAS wiring through the service ensure the conflict path
is write-free first. This ADR records the approach that satisfies that
precondition and the service-level design built on it.

## Decisions

### 1. No-content-write conflict path: reorder domain `putValue`, do not pre-check in the service

The domain `TranslationStore.putValue` (which implements both `PutValue` and
`CompareAndPutValue`) now reads the value row and completes the base-version
check **before** `ensureKeyTx`, inside the revision-row lock:

```
lockApplicationRevisionRowTx          (first statement, unchanged)
requireEnvironmentRow / NamespaceRow / LanguageRow   (unchanged order)
readValueTx                            (moved BEFORE ensureKeyTx)
  ├─ missing + baseVersion ≠ 0  → ErrValueVersionConflict   (no content write)
  ├─ missing + baseVersion = 0  → ensureKeyTx, insertValueTx, advance revisions
  └─ present
       ├─ version ≠ baseVersion → ErrValueVersionConflict   (no content write)
       └─ version = baseVersion → ensureKeyTx (read-only no-op: a present
                                    value row proves its key row exists via
                                    the migration 0010 FK), then no-op or update
```

Why this is safe and behavior-preserving:

- **A present value row proves its key row exists.** Migration 0010 declares
  an immediate (non-deferrable) composite FK from `translation_values` to
  `translation_keys`, so on every path that reaches `ensureKeyTx` with an
  existing value, `ensureKeyTx` is a read-only no-op. The only path where
  `ensureKeyTx` can insert is the missing-value writing path, which is
  reached only after the base-version check has passed.
- **Sentinel precedence is unchanged.** The environment → namespace → locale
  existence checks still run first and unchanged; the conflict sentinel still
  follows them; a missing value is not an error by itself. The observable
  contract (same sentinels, same actual-change no-op rule, same revision
  effects) is identical to P2-006 — only the statement order inside the
  transaction changed. ADR-0029's semantics are not redefined; this is an
  implementation-order amendment to its `putValue`, recorded here because
  ADR-0030 made the write-free order a precondition for recording conflicts.
- **R1 follow-up: the redundant `ensureKeyTx` SELECT on the present-value
  path was removed.** A present value row proves the key-presence row exists
  (the migration 0010 foreign key is immediate and enforced on both backends
  — SQLite asserts `PRAGMA foreign_keys = ON` at connection open), so the
  ensure was a SELECT that always found the key, paid on every present-value
  write. Removing it follows the same skip-check FK trust the read paths
  (`GetValue`, `GetKey`, `ListKeys`, `ListValues`) already rely on; the
  former `keyCreated` term in the no-op check was already documented as
  defensive-only in P2-006. The missing-value writing path keeps its
  `ensureKeyTx` (the key may genuinely be absent there).
- **A service-level pre-check was rejected.** Reading the value in the service
  before calling `CompareAndPutValue` would be a TOCTOU read: on PostgreSQL
  read-committed the store's locked re-check can observe a newer state than
  the service's pre-read (e.g. a concurrent `DeleteKey` removing the key
  between the two), and the conflict could still fire after `ensureKeyTx`
  inserted. Only completing the check inside the store, under the
  revision-row lock and before any content write, makes every conflict branch
  satisfy the no-content-or-revision-write invariant **by construction**.

The invariant is pinned by `internal/domain`
`TestTranslationCompareAndSwapConflictIsWriteFree` and
`TestTranslationCompareAndSwapStaleConflictIsWriteFree`, which run the
conflict inside an ambient `*sql.Tx` that then **commits** and assert no key
row, no value row, no namespace-revision row, and no content-revision advance
— on both backends. The missing-key test probes inside the ambient
transaction precisely because the pre-reorder order inserted the key row
there before returning the conflict; asserting its absence inside the
transaction (not only after rollback) is what pins the invariant against a
regression to that order.

**Precision of the invariant (P2-008 R1, ux/spec/tests/quality minors).**
The guarantee is *no content or revision write* — no translation-table write
and no revision advance — not the absence of any physical row rewrite. The
revision-row lock is a no-op `UPDATE application_revisions SET
structure_revision = structure_revision` that physically rewrites the lock
row (a dead tuple on PostgreSQL) while changing no data; the tests therefore
assert the content/revision invariant, and the code comments use the precise
wording rather than the earlier "write-free" shorthand (which the test
function names keep as identifiers only).

### 2. `ErrValueVersionConflict` maps to a recorded 409 known-failure outcome

With the no-content-write path in place, `classifyDomainError` now maps
`domain.ErrValueVersionConflict` to **409 `value_version_conflict`,
known=true** — the mapping ADR-0030 reserved for this task. A same-value race
loser therefore gets a **recorded** 409: the outcome commits atomically with
the completed idempotency record (which wrote nothing else), and a retry with
the same ULID replays the 409 instead of re-executing. An intentional retry
after resolving the conflict requires a fresh ULID, exactly like every other
recorded outcome (ADR-0011). Infrastructure failures still map to
500/known=false and roll back into idempotency recovery.

The service's `PutValue` mutate function uses a **dedicated conflict branch**
rather than the generic `fail()` helper, because RT-001 requires the conflict
to *present the latest value for explicit resolution*:

- On `ErrValueVersionConflict` the handler re-reads the current value with
  `store.GetValue` **inside the same transaction**. The revision-row lock
  taken by `CompareAndPutValue` as its first statement is held to transaction
  end, so no concurrent mutator can commit while the re-read runs — the
  observed latest value is stable and exact. The re-read makes no content
  or revision write, preserving the round-1 F2 invariant.
- The first-execution `MutationResult.Value` carries that latest value
  (version + bytes) for the future HTTP layer to present (P2-009).
- The recorded **summary** cannot carry value content (the closed
  non-secret field set of ADR-0011), so it carries
  `revisionVector.valueVersion` — the current per-value version as a decimal
  string, with `"0"` encoding *missing* (matching the base-version-0-requires-
  missing rule). A replay therefore still reports which version was current
  at conflict time; the HTTP layer re-fetches the value itself on replay,
  since replays never re-read domain state (the `MutationResult` domain fields
  are zero on replay by design).

### 3. Command and payload-hash shape: `BaseVersion *int64` on `PutValueCommand`

The optimistic write is the **same operation** as the P2-007 value write —
`putTranslationValue` on the same route template — with the base version as an
additional request parameter, mirroring how a conditional PUT carries
`If-Match` on the same resource endpoint (API-001 revision/ETag support; the
exact wire shape is P2-009 scope). Concretely:

- `PutValueCommand` gains `BaseVersion *int64`: nil keeps the unconditional
  P2-007 write byte-for-byte; non-nil makes the write a compare-and-swap
  (`store.CompareAndPutValue`). A **negative** base version is a malformed
  request, rejected before the primitive with 400 `invalid_argument` (the
  same mapping the domain `ErrInvalidBaseVersion` sentinel carries) — it is
  not a stale-write race.
- The API-008 canonical payload hash body becomes `{"value":…}` for an
  unconditional write and `{"baseVersion":N,"value":…}` for a compare-and-
  swap. A nil base version produces **byte-identical** output to the P2-007
  body, so existing idempotency records remain valid. Consequences, all
  asserted by the conformance suite:
  - same ULID + same base version + same value → replay;
  - same ULID + different base version → 409 `idempotency_payload_mismatch`;
  - same ULID + different value → 409 `idempotency_payload_mismatch`;
  - same ULID + CAS-vs-unconditional shape change → 409 payload mismatch.
- A separate operationId was rejected: it would split the idempotency scope
  for what is contractually one update operation, and would let a client
  alternate conditional/unconditional writes under one ULID without a payload
  mismatch.

### 4. API-008 ordering: the freshness check lives inside the DoTx handler

The base-version **freshness** check runs only inside the idempotency `DoTx`
handler, which the primitive executes solely for a first-time execution. The
primitive's processing order (ADR-0011 §3: expiry → record lookup → replay →
only then handler) therefore guarantees the completed-record lookup precedes
the stale value-revision rejection: an own-commit retry (same ULID, same base
version, same value — hashing identically) replays the original 200 even
though its own commit advanced the per-value version past the base version,
and rewrites nothing. The service validates only the base version's **sign**
before the primitive; it never pre-checks freshness outside the handler. This
is the load-bearing ordering the P2-008 plan text requires, and
`own_commit_replay_ordering` pins it on both backends.

### 5. Concurrency expectations proved by the suite

- **Same-value race (different ULIDs):** both handlers execute; the domain
  serializes on the revision-row lock; exactly one commits and the other
  records a 409 whose presented latest value is the winner's committed value;
  the content revision advances exactly once. Proven on a present value and
  on a missing key (base 0) — the latter being the exact round-1 F2 hazard
  scenario.
- **Independent cells:** concurrent CAS writes to different keys and
  different locales with the same base version all commit independently; the
  content revision advances once per commit (RT-001: no exclusive edit locks,
  no cross-cell coupling).
- **Concurrent idempotent retry (same ULID):** the primitive single-flights;
  exactly one execution, the per-value version advances exactly once, every
  other caller replays, and exactly one audit event is emitted.

### 6. Test-infrastructure fix: `recordingAuditLog` is now mutex-guarded

The P2-007 `internal/translations` test helper `recordingAuditLog` appended
audit events without a lock. The P2-008 concurrency tests are the first to
commit mutations concurrently in that package, and the race detector flagged
the helper (not production code — `runMutation` emits audit events after
commit, and the conformance suite's equivalent recorder was already
guarded). The helper now mirrors the conformance suite's `recordingAudit`
(mutex + `count`/`snapshot` accessors); the pre-existing single-threaded
assertions were updated to the accessors. No production behavior changed.

## Scope boundaries (what this task deliberately does not do)

- **No HTTP endpoints.** The canonical REST routes, the wire shape of the
  base version (header vs body field), and the 409 conflict-response body are
  P2-009 scope; this task exposes the service-level command/result contract
  and fixes the payload-hash identity now so idempotency records are stable
  across that wiring (the same approach ADR-0030 took for the route
  templates).
- **No realtime broadcast.** RT-001's "broadcast every committed edit" is the
  Phase 5 change-feed scope (P5-001 lists P2-008 as a dependency); this task
  delivers the optimistic-conflict half of RT-001 (base revisions, 409 on
  same-value races, independence, latest-value presentation).
- **No domain API redefinition.** `CompareAndPutValue`'s signature and
  semantics are unchanged (ADR-0029); only the internal statement order of
  `putValue` changed (decision 1).
- **No bulk/exact-replace CAS.** Bulk upsert and exact replace keep their
  own concurrency contracts (P3-005, Phase 4).

## Consequences

- P2-009 can mount the conditional value write directly: the service result
  already carries the recorded status/summary/code, the first-execution
  latest value for conflict presentation, and the replay-safe
  `revisionVector.valueVersion`.
- **P2-009 deferral — a replayed 409 carries no latest value (R1 spec
  minor).** A replay returns the recorded status and bounded summary only;
  the domain fields (including the conflict's latest value) are zero on
  replay by design, because API-008 replays never re-read domain state. The
  recorded summary carries `revisionVector.valueVersion` (the per-value
  version current at conflict time, `"0"` encoding missing), so P2-009 must
  re-fetch the current value via the read path when rendering a replayed
  conflict response, and may compare it against the summarized version to
  detect that the value has moved on since the conflict.
- **P2-009 note — revisionVector key asymmetry (R1 ux minor).** The success
  summary of a value write carries `revisionVector.contentRevision` (the
  environment content revision after the write), while the conflict summary
  carries `revisionVector.valueVersion` (the per-value version current at
  conflict time). The two keys answer different questions (scope revision vs
  cell version) and are intentionally not unified; P2-009's conflict-response
  schema should document both keys so clients do not read one as the other.
- **Accepted risk — ABA across delete/recreate (R1 ux minor).** Per-value
  versions reset to 1 when a value is deleted (`DeleteValue` removes the row;
  the next write starts at version 1 — ADR-0029 §4), so a stale
  `baseVersion = 1` held from a previous incarnation of a cell can
  compare-and-swap-succeed against a NEW incarnation of the same cell
  (read v1 → value deleted → value re-created at v1 → stale CAS with base 1
  commits). This is the classic ABA shape and is accepted per DOM-011/
  ADR-0029: the per-value version is the edit-conflict currency, and no
  cross-incarnation epoch exists in v1. Clients that need incarnation
  discrimination must add their own epoch; P2-009 client guidance should say
  so.
- **P5-001 forward-looking note (R1 spec minor).** The no-op revision-row
  lock `UPDATE application_revisions SET structure_revision =
  structure_revision` physically rewrites the lock row on every mutation
  (including no-ops and recorded conflicts). When P5-001 generalizes the
  durable change feed, change capture must be scoped to actual content
  changes (the translation tables and the revision columns), not to physical
  row writes — otherwise every mutation would emit spurious change-feed
  events, and no-op writes would look like edits. The per-value version
  advancing exactly once per committed actual change remains the reliable
  change signal.
- The round-1 F2 no-content-write invariant is now enforced by construction
  at the domain layer for the conflict sentinel, not by call-site audit
  alone; any future mutate function that can raise a known=true sentinel
  after a content write must still not route it through `fail()` (the
  `fail()` doc comment retains the rule).

## R1 review minors (2026-12-22): findings and resolutions

All six R1 reviewers passed the task; the remaining minors are resolved
here. Code/comment changes are in the files cited; documentation-only items
live in this ADR.

1. **"Write-free" wording overstated (ux/spec/tests/quality minors).** The
   no-op revision-row lock UPDATE physically rewrites the lock row, so the
   comments now state the precise tested invariant — *no content or revision
   write* (no translation-table write, no revision advance) — at
   `internal/domain/translations.go` (CompareAndPutValue/putValue docs and
   the in-transaction comment), `internal/translations/service.go` (conflict
   branch, `fail()` doc), `internal/translations/translations.go`
   (`classifyDomainError` doc), and both P2-008 test files. Test function and
   case names keep the shorthand as identifiers only.
2. **ABA across delete/recreate unacknowledged (ux minor).** Documented as an
   accepted risk in Consequences (per-value versions reset to 1 on delete per
   ADR-0029 §4; no cross-incarnation epoch in v1).
3. **Error-prefix inconsistency (ux minor).** The negative-base-version error
   now uses the same `put translation value base version:` prefix family as
   the other `putValue` validation errors (was `compare and put value:`).
4. **revisionVector key asymmetry (ux minor).** Success summaries carry
   `contentRevision`, conflict summaries carry `valueVersion`; documented for
   P2-009 in Consequences.
5. **Replayed 409 carries no latest value (spec minor).** Documented as an
   explicit P2-009 deferral in Consequences (replays never re-read domain
   state; the summary's `valueVersion` lets the HTTP layer detect movement).
6. **valueBody marshal failure mapped to 400 (spec/quality minors).** Now
   500 `internal_error`, mirroring `runMutation`'s HashEnvelope failure
   mapping: the body document is a fixed shape over already-validated inputs,
   so a failure is a server-side contract-construction bug.
7. **Redundant existence checks on the missing-value conflict re-read (perf
   minor).** Deliberate keep, documented at the call site: the conflict path
   is rare, the redundancy is bounded at four reads on the missing-value
   sub-path only, and the alternatives (redefining the ADR-0029-guarded read
   API or adding a classification-free read) carry a worse correctness trade.
8. **Redundant `ensureKeyTx` SELECT on the present-value path (perf/quality/
   coherence minors).** Removed: the migration 0010 FK (immediate, enforced
   on both backends) proves the key row exists there; see decision 1.
9. **CAS sentinel-precedence test gap (coherence/tests minors).** Added
   `TestTranslationCompareAndSwapSentinelPrecedence`: stale base + missing
   namespace/environment/locale/application reports that scope's sentinel,
   never `ErrValueVersionConflict`.
10. **CAS base-0 on present-key-missing-value test gap (tests minor).** Added
    `TestTranslationCompareAndSwapBaseZeroOnPresentKeyMissingValue`: base 0
    creates the value at version 1 under the existing key without duplicating
    the presence row; a second base-0 write then conflicts.
11. **`conflict_write_free` did not probe `translation_namespace_revisions`
    (tests minor).** The conformance case now probes it (no row for the
    conflicted scope).
12. **Unverifiable process claim (spec minor).** The "verified to FAIL
    against the pre-reorder order" claim was softened to a description of
    what the test pins and why (no git history exists to evidence the
    process claim).
13. **P5-001 forward-looking note (spec minor).** Documented in Consequences:
    the no-op lock UPDATE physically rewrites the lock row on every mutation,
    so P5-001's change capture must key on actual content changes, not
    physical row writes.

## Verification

- `make conformance SUITE=optimistic_writes` — 9 cases on both SQLite and
  PostgreSQL against the current production migrations, through the
  `cmd/conformance` adapter with the common verification envelope (wrapper:
  `scripts/conformance/optimistic_writes.sh`; registered in
  `conformance.SuiteManifest`):
  `cas_lifecycle[DOM-011,RT-001]`,
  `same_value_race_409[RT-001,DOM-011]` (present-value and missing-key
  scenarios),
  `independent_cells_commit[RT-001]`,
  `own_commit_replay_ordering[API-008,DOM-011]`,
  `concurrent_idempotent_retry[API-008]`,
  `payload_mismatch_409[API-008]`,
  `expiry_410[API-008]`,
  `conflict_write_free[DOM-011,RT-001]`,
  `conflict_replay_recorded[API-008,RT-001]`.
- `make test` additions:
  - `internal/domain` `translations_p2_008_test.go`:
    `TestTranslationCompareAndSwapConflictIsWriteFree`,
    `TestTranslationCompareAndSwapStaleConflictIsWriteFree` (ambient-tx
    commit proofs on both backends; the missing-key test probes inside the
    transaction, which is what pins the invariant against the pre-reorder
    statement order),
    `TestTranslationCompareAndSwapSentinelPrecedence` (R1 item 9),
    `TestTranslationCompareAndSwapBaseZeroOnPresentKeyMissingValue` (R1
    item 10).
  - `internal/translations` `service_p2_008_test.go`:
    `TestServiceCompareAndPutValueLifecycle`,
    `TestServiceCompareAndPutValueOwnCommitReplay`,
    `TestServiceCompareAndPutValueSameValueRace`,
    `TestServiceCompareAndPutValueConcurrentIdempotentRetry`,
    `TestServiceCompareAndPutValueIndependentCells`,
    `TestServiceCompareAndPutValueExpiry`,
    `TestServiceCompareAndPutValueConflictIsWriteFreeRecorded`; plus the
    `TestClassifyDomainError` expectation update (409/known=true) and the
    `recordingAuditLog` mutex fix (decision 6).
- `go build ./...`, `go vet ./...`, `gofmt -l` on changed files, and
  `go test ./... -p 1` (including `tests/architecture` import-graph
  enforcement) pass; `go test -race ./internal/translations/ ./internal/domain/`
  passes.
