# ADR 0051: P4-001 directional diff computation (dual-environment consistent read, full-state taxonomy, deterministic change-set identity)

- **Status:** Decided (P4-001 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Requirements:** DFF-001, DFF-002. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P4-001. Depends on P2-006 (translation storage) and P3-001 (consistent snapshot reads) — both complete. Evidence: `make conformance SUITE=diff_taxonomy` (11 cases) passing on SQLite and PostgreSQL, `internal/domain` pure-computation unit tests, and `internal/translations` service tests on both backends (`-race -p 1`). The golden change-set hash was additionally cross-verified during implementation with an independent Python SHA-256 computation over hand-transcribed canonical document bytes (not derived from the Go implementation). Live receipt binding against these vectors is P4-003 scope; the HTTP presentation routes, pagination, and diff export are P4-002 scope.

## Context

DFF-001 allows any two distinct environments of one application to be compared in either direction (cross-application diff is outside v1); DFF-002 defines the full-state change taxonomy — source-only keys are target creations, target-only keys are target deletions, and shared keys compare every application language with source-only values as creations, target-only values as deletions, unequal present values as modifications, and missing versus empty distinct — returning value-level details and key-level summaries. P4-002 (presentation APIs), P4-003 (preview receipts binding "relevant content revisions, application structure revision, and a change-set hash" per DFF-004), P4-004 (copy planning), and P4-007 (exact replace, which "diffs the desired payload against the current target using DFF-002") all build on this computation, so its semantics had to be pinned exactly once, at the domain/storage level.

Three existing patterns constrained the design: (1) the P3-001 export read — one read-only repeatable-read transaction, set-based content reads, skip-check structure reads proving each scope exactly once, assembly and validation after commit; (2) the closed common-v1 `changeCounts` semantics ("Key deltas are separate from value deltas. Null to any string (including empty) creates a value; string to null deletes one; unequal strings modify one. Key creation/deletion includes its present cells in value deltas; an all-null created key changes key presence but creates zero values", with `missingValues` declared "a state count, not a delta"); (3) the domain package's boundary rules (ADR-0002 stdlib-only; `TestNoAggregateOrchestration` pins every store's exported method set and every table's owning file).

## Decisions

### 1. Pure computation in the domain package; consistent read in the translations service

`internal/domain/diff.go` (stdlib-only, no SQL, no store methods, no authorization decisions — the absence-test allowlists are untouched) owns the taxonomy types and `domain.ComputeDiff(locales, source, target)`, a pure function over already-read rows. `internal/translations/diff.go` owns `Service.DiffEnvironments`: validation, application resolution, authorization, the one consistent dual-environment read, and the change-set identity. No new `TranslationStore` methods were needed — the P3-001 `ListSnapshotKeys`/`ListSnapshotValues` set-based reads serve both sides unchanged.

### 2. Direction semantics and the exact count contract

A diff is directional: source → target describes the operations that would make the TARGET match the SOURCE, so the post-state of the comparison is the source side. The counts follow the common-v1 `changeCounts` vocabulary exactly:

- `createdKeys`/`deletedKeys`: source-only / target-only keys; `modifiedKeys`: shared keys with at least one value delta; `unchangedKeys` is added for full-state completeness.
- `createdValues`/`deletedValues`/`modifiedValues`: value deltas. Key creation/deletion includes its present cells (a created key contributes its present source cells; a deleted key its present target cells); an all-missing created key creates zero values.
- `missingValues` is a STATE count, not a delta: the post-state (source-side) missing cells across every source key. A string → null deletion therefore increments BOTH `deletedValues` (the delta) and `missingValues` (the post-state) — the overlap is deliberate and matches the schema's own description.
- `unchangedValues`: present-and-equal cells of shared keys.

Missing versus empty stays distinct (DOM-009): the empty string is a PRESENT value, so source-missing versus target-empty is a deletion, source-empty versus target-missing is a creation, and each detail carries both sides' exact states (`Present` + `Text`) so the distinction is explicit on the wire, never inferred.

### 3. Output shape: delta details, full-state key summaries, deterministic order

`DiffResult.Values` carries one entry per cell WITH a delta (created/modified/deleted) — unchanged cells are summarized per key (`missingValues`/`unchangedValues`) rather than repeated as detail rows, because at DFF-006 scale (200,000 values) a full-state detail list would be dominated by unchanged cells and the unchanged state is fully derivable from the two snapshots. `DiffResult.Keys` carries one summary per key present in EITHER environment (the full-state key-level view), each with its key-level change and per-key value counts. Both lists are sorted in Go by (namespace, key[, locale]) ascending ASCII, so both backends produce byte-identical results regardless of storage collation or read order; the pure function sorts its output, so input order is irrelevant (pinned by `TestComputeDiffOutputOrderIndependent`).

### 4. One repeatable-read transaction reads BOTH environments

`DiffEnvironments` begins ONE read-only transaction at `sql.LevelRepeatableRead` (reusing the P3-001 `beginExportTx`) and reads, in the deterministic sentinel order: the application revisions row (existence + structure revision), each environment's content revision via `domain.EnvironmentContentRevisionOn` (existence + relevant content revision; a missing row classifies 404 `environment_not_found`), the ordered locale list, the ASCII-sorted namespace set, and the two set-based content reads per side — nine statements total, independent of the namespace count. Assembly, `domain.ComputeDiff`, and the change-set hash run AFTER the commit, so the snapshot is held only for the database reads. The returned `SourceVector`/`TargetVector` carry each side's relevant content revision under the SHARED application structure revision and exportStructureHash (locales and namespaces are application-scoped), which is exactly the binding DFF-004 names for receipts. The conformance suite proves the guarantee under concurrency: while a writer performs a known interleaved write sequence, every observed (source revision, target revision) pair must be one that coexisted at a real instant — a diff reading the two environments in separate transactions could observe a pair that never coexisted; the single transaction makes that impossible on both backends.

### 5. Authorization and validation order

Processing order matches the exports (validate → resolve → authorize → read), so the error contract is grant-independent. Identical source and target is a 400 `invalid_argument` rejected BEFORE authorization (DFF-001's identical-environment rejection is a malformed request, never a silently empty diff). Authorization is `content.read` at WHOLE-ENVIRONMENT scope on BOTH sides, fail-closed (AUTH-003/AUTH-009): a diff reveals both environments' content, so a caller holding read on only one side — or namespace-scoped grants on every namespace, or write-only — is denied 403; the read is never silently narrowed to the granted side. Cross-application diff is structurally absent (the command names exactly one application); environment slugs are application-scoped, so a slug existing only in another application classifies 404.

### 6. Deterministic change-set identity, revisions excluded

`EnvironmentDiff.ChangeSetHash` is the SHA-256 over the canonical (RFC 8785, the same codec the snapshots use) kind `diff-change-set` document binding: the ordered pair identity (application, source, target), the shared structure dimensions (ordered locales, ASCII-sorted namespaces), and the COMPLETE taxonomy — every value-level delta with both sides' states (encoded string-or-null exactly like the snapshot-v1 values encoding, so missing versus empty stays distinct in the hash input) and every key-level summary with its counts. The revision vectors are deliberately EXCLUDED: DFF-004 binds "relevant content revisions, application structure revision, and a change-set hash" as separate receipt components, so revisions and change set validate independently (pinned by `TestComputeChangeSetHashUnits`). Because the encoding is canonical and every list is sorted, both backends produce identical hashes for identical states — pinned by the golden constant `sha256:4fac83b9…b1b8e9` in the conformance suite, which was cross-verified during implementation with an independent Python SHA-256 computation over hand-transcribed document bytes to avoid ratifying a self-consistent bug.

### 7. Scope exclusions (deliberate)

- HTTP presentation routes, operationIds, summary counts, paginated value details, key summaries, and the full diff export: P4-002 (DFF-002/API-001 presentation).
- Preview receipts, receipt validity, and receipt binding of these vectors and the change-set hash: P4-003 (DFF-004).
- Previous-environment mirror planning: P4-004 (DFF-003); atomic apply and the outbox integration: P4-006; exact replace apply: P4-007 (which reuses `domain.ComputeDiff` for the desired-payload diff per DFF-007).
- A statement-count pin for the nine-statement read (the P3-001 `TestExportStatementCounts` pattern) remains optional hardening for a later review round.

## Concurrency note

P4-001 and P4-005 (transactional outbox) were implemented concurrently in one working tree. The shared files were edited additively and cooperatively: `conformance/harness_smoke.go` gained both manifest entries and `docs/adr/README.md` both index rows. The outbox task's ADR took number 0050 first; this ADR is 0051. The outbox task's uncommitted migration 0016 currently makes two pre-existing deletion-fixture tests fail in the shared tree (pinned-DDL drift — `TestDeletionFixtureRevalidation`, `TestDeletionPrimitivesSuite_DOM_010_OPS_004`); this was verified via a clean-baseline git worktree to be caused exclusively by that in-flight migration, not by this task's changes, which leave both tests passing when applied alone.
