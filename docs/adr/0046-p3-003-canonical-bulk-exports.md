# ADR 0046: P3-003 canonical bulk exports — format-completeness evidence

- **Status:** Decided (P3-003 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Requirements:** API-002, API-007. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P3-003. Depends on P3-002 (complete, ADR-0044) and P3-001 (complete, ADR-0043). Evidence: `make conformance SUITE=canonical_exports` (9 cases) passing on SQLite and PostgreSQL; `make conformance SUITE=snapshot_reads` (P3-001) and `make conformance SUITE=snapshot_files` (P3-002) still passing; `internal/canonical`, `internal/translations`, and `internal/api/translationapi` unit tests passing.

## Context

API-007 requires a *canonical lossless format preserving namespace, key, locale, missing-versus-empty state, and revision*, with golden exports covering missing, empty, dotted keys, Unicode, revisions, and gzip. P3-001 (ADR-0043) implemented the export endpoints and the canonical codec (`internal/canonical/`): the snapshot JSON and NDJSON representations already carry every key with its full values map (JSON `null` for missing, `""` for present-empty, exact UTF-8 string for present values) and per-value revisions, inside one atomic repeatable-read snapshot. P3-002 (ADR-0044) added disk-backed materialization without changing the wire format. The P3-001 `snapshot_reads` suite proved revision-vector/ETag coherence with a minimal deterministic seed (one present value, one empty string, one missing value, one dotted key).

P3-003's plan text states: *"The export endpoints already exist from P3-001/P3-002 — this task ensures the canonical export FORMAT is complete and correct."* The implementing agent explored the P3-001/P3-002 export code (`internal/translations/export.go`, `export_file.go`, `internal/api/translationapi/export.go`, `internal/canonical/snapshot.go`, `internal/domain/translations.go` `ListSnapshotKeys`/`ListSnapshotValues`) and found the format already complete: `assembleExportSnapshot` emits every declared locale for every key (missing → `Present=false` + revision `"0"`, present → exact bytes + per-value version), declared namespaces with zero keys are emitted with empty keys arrays, and `canonical.ValidateSnapshot` recomputes the export-structure hash from the declared export before any snapshot is returned. No production code gap was found.

The gap was **evidence**: no conformance suite specifically proved format completeness across the full API-007 dimension set (missing, empty, dotted keys, Unicode, per-value revisions, gzip) with golden files, for both environment and namespace scopes in both canonical representations.

## Decisions

### 1. No production code changes — the canonical format was already complete

Exploration confirmed every API-007 format dimension is already preserved by the P3-001/P3-002 implementation:

- **Keys (including dotted keys):** `ListSnapshotKeys` reads every key presence; `assembleExportSnapshot` emits them sorted ASCII within each namespace. Dotted keys (e.g. `hello.world`) are stored and exported as flat strings — the canonical format never splits them into nested objects (that ambiguity is explicitly P3-004 convenience-format scope).
- **Locales:** every key carries every declared locale in its values/revisions maps (`validateKeyLocales` enforces this); missing locales are explicit `null` + revision `"0"`, never omitted.
- **Revisions:** each present value carries its own per-value version (`TranslationValue.Version`); missing values carry `"0"`. One snapshot can carry revisions `"0"`, `"1"`, `"2"`, … simultaneously.
- **Missing vs empty:** `canonical.Value{Present: false}` marshals as JSON `null`; `canonical.Value{Text: "", Present: true}` marshals as `""`. The codec distinguishes absent-property, null, and empty-string at the model level (`Value.Present`).
- **Unicode:** the canonical codec emits raw UTF-8 (no `\uXXXX` escaping), verified byte-exact in the suite.
- **One snapshot:** the repeatable-read transaction (P3-001) guarantees the body and revision vector describe a single database state.

The task therefore delivers the missing **conformance evidence** rather than new production code. This is the correct scope split: P3-001/P3-002 built the mechanism; P3-003 proves the format contract.

### 2. A dedicated `canonical_exports` conformance suite with its own golden files

The suite (`conformance/canonical_exports_suite.go`, registered in `conformance.SuiteManifest` as `canonical_exports`) contains 9 cases, each driving the real production export endpoints over HTTP through the full P2-009 stack on every selected backend leg:

| Case | Proves |
|---|---|
| `environment_export_preserves_all_states` | Complete-environment JSON export preserves every datum field-by-field against an independently constructed expectation |
| `namespace_export_preserves_all_states` | Namespace-scoped JSON export preserves all states of the selected namespace with the per-namespace content revision |
| `ndjson_export_preserves_all_states` | NDJSON representation preserves the same data; header + key records with namespaces; exactly one LF per record |
| `missing_vs_empty_byte_distinct` | Raw response bytes show `null` (missing) and `""` (empty) as byte-distinct in both formats |
| `per_value_revisions_preserved` | One snapshot carries per-value revisions `"0"` (missing), `"1"` (written once), `"2"` (written twice) |
| `unicode_dotted_keys_byte_exact` | Unicode values survive as raw UTF-8 (no `\u` escapes); dotted keys appear verbatim |
| `json_ndjson_semantic_equivalence` | Both representations decode to the same `canonical.Snapshot` (`canonical.Equal`); ETags differ (format bound into algorithm v1) |
| `gzip_preserves_exact_bytes` | Gunzipped body is byte-identical to the identity representation for both formats; weak ETag recomputes from uncompressed bytes |
| `canonical_export_golden_files` | Byte-identical golden files on both backends for environment+namespace × JSON+NDJSON, plus a revision-vector/ETag golden |

The deterministic seed (`seedCanonicalFormatContent`) exercises every dimension in one environment across two namespaces and two locales: a key with all values missing, a dotted key with a present value and a present empty string, a key with Unicode values in both locales, a key with divergent per-value revisions (en=2, de=1), and a cross-namespace missing value.

### 3. Golden files live in a dedicated `docs/contract/fixtures/canonical-exports/` directory

The existing `docs/contract/fixtures/snapshots/` directory holds the P3-001 `snapshot_reads` golden files (minimal seed). The P3-003 golden files use a richer seed and are pinned separately in `docs/contract/fixtures/canonical-exports/`:

- `environment-export-canonical-v1.json` / `.ndjson` — complete-environment export
- `namespace-export-canonical-v1.json` / `.ndjson` — namespace-scoped export
- `revision-vector-etag-v1.json` — revision vector, representation hashes, and strong/weak ETags for all four representations

The suite reuses the existing `snapshotFixtureRoot` / `revisionGolden` / `assertGoldenRevision` helpers from `snapshot_reads_suite.go`, so the golden verification logic (independent recomputation from actual bytes) is identical across both suites. The golden files are generated once from the SQLite leg (deterministic across backends because the canonical codec sorts in Go, not in the storage layer) and committed; the suite compares actual bytes against them on every backend leg.

### 4. The per-locale convenience JSON format remains P3-004 scope

API-007 also requires a per-locale nested JSON convenience format. That format is deliberately **not** served by the export handler (the `negotiateExportFormat` comment states: *"The convenience locale-JSON format is P3-004 scope and deliberately not served here"*). P3-003 covers only the canonical lossless formats (canonical JSON + canonical NDJSON). The `locale-json` format name is already reserved in `canonical.ComputeETag`'s format validation, so P3-004 can add it without an ETag algorithm change.

## Alternatives considered

- **Extend the existing `snapshot_reads` suite** instead of creating a new one: rejected because P3-001's suite has its own focused seed and golden files tied to revision-vector/ETag coherence evidence; mixing format-completeness cases would blur the evidence trail for both tasks. The plan names `canonical_exports` as the verification suite for P3-003.
- **Change the canonical format** to address hypothetical gaps: rejected because exploration found no gaps — the format already preserves every API-007 dimension. Changing a ratified wire format without a demonstrated defect would violate the schema-versioning contract (ADR-0009).
