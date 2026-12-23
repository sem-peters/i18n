# P0 adapter/smoke remediation — final profile integration

Date: 2026-12-22  
Scope: `benchmark/datasetadapter/**`, `benchmark/smoke/**`, `benchmark/commands/**`, and `cmd/benchmark/**`.

## Integrity statement

The only accepted normative profile identity is:

- Profile version: `2026-12-22`.
- Profile SHA-256: `1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`.
- First-1,000 operation digest: `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`.
- Full seed: `i18n-reference-v1|2026-12-21|0x5eedc0de`. The seed date is part of the unchanged seed string and is not the profile version.

No real SQLite or PostgreSQL backend, product HTTP service, reference hardware, or 60-minute acceptance run was executed. Synthetic smoke and recorder-mechanics tests are not acceptance evidence. Reference reports remain `acceptance_eligible=false` and `performance_status="not_measured"`; incomplete reference evidence returns `not_evaluated` and a nonzero exit.

## Owned implementation

### Identity and independent verification

- `benchmark/datasetadapter/profile_identity.go` pins the final profile/operation identities and compares full `validation.Seed`, `validation.Profile`, and profile SHA rather than using `SeedHex` as identity.
- `benchmark/datasetadapter/profile.go` independently recomputes every ADR key/value, initial revision, count, distribution bucket, and profile fingerprint. Manifest comparison covers counts, shape, full seed, profile metadata/source/SHA, catalog source/SHA, and schema version.
- `benchmark/datasetadapter/eligibility.go` adds `ProfileVerifier`, `NewFactoryWithContext`, and `ReferenceEligibilityEvidence`. Legacy reference construction fails closed. Arbitrary declared validity, fingerprints, schema strings, and `Synthetic()==false` do not clear the remaining blockers.
- `benchmark/datasetadapter/factory.go` binds full seed/profile identity, uses independent reference fingerprints, and requires operation-specific ordinals for reference requests.

The field-by-field probe in `profile_test.go` confirms all current manifest fields match. An earlier stale dataset profile metadata/SHA mismatch was corrected by the dataset owner; the strict helper was not weakened.

### Final operation order and target mapping

- `benchmark/datasetadapter/operation_order.go` implements the 1,000-request superblock:
  - `superblockOrdinal = floor(globalRequestOrdinal/1000)`.
  - `subjectRequestOrdinal = floor((globalRequestOrdinal%1000)/10)`.
  - `subject = globalRequestOrdinal%10`.
  - Operations depend on `subjectRequestOrdinal`, never `globalRequestOrdinal%100`.
  - Read ordinals are `0..3419999`, metadata ordinals `0..143999`, and write ordinals `0..35999`.
  - `OperationSequence` and `OperationOrdinalRequestFactory` alias the runner types, including superblock, ordinal-in-superblock, and subject-request fields.
- `benchmark/datasetadapter/operations.go` implements the final write mapping exactly:
  - `localeIndex = writeOrdinal%20`.
  - `nonLocaleOrdinal = (floor(writeOrdinal/20)*7919)%1000000`.
  - Mixed-radix application/environment/namespace/key decode follows the profile.
  - Every generated write uses base revision `1` and exact value `benchmark-write-<writeOrdinal>`.
- `benchmark/datasetadapter/coverage.go` adds raw `OperationCoverageRecord` and a concurrent `ExecutionCoverageRecorder`. Records carry global request/sequence, operation and write ordinals, subject/superblock coordinates, full target coordinate, and completed/good status. The recorder validates every record against the final operation and coordinate mapping.
- `WriteExecutionCoverage.HasCompleteReferenceShape` is a structural check only. It does not prove provenance, a real backend, or an observed run. Deterministic analysis and synthetic recorder records cannot satisfy reference acceptance by themselves.

### Native status and requirement reporting

- `benchmark/commands/status.go` separates `dataset_content_status` from reference acceptance. Reference mode returns `valid` only when content, independent profile, structured product schema/codec/read-view evidence, system/backend/performance provenance, and observed execution coverage all pass. Otherwise valid content returns `not_evaluated`/nonzero; invalid content returns `failed`/nonzero.
- Deterministic sequence analysis has `observed_run=false` and cannot satisfy reference acceptance. Missing execution evidence also returns `not_evaluated`.
- Smoke reports use `mechanics_valid` with `status_scope="smoke-mechanics-only-not-reference-acceptance"`, never reference-valid.
- `benchmark/commands/benchmark_smoke.go` publishes the exact top-level requirement union and per-suite sets:
  - Copy: `DFF-006`, `PERF-004`, `PERF-005`.
  - Exact replace: `DFF-006`, `DFF-007`, `PERF-004`, `PERF-005`.
  - Auto-translation: `TR-005`, `PERF-004`, `PERF-005`.
  - Sustained: `PERF-002`, `PERF-004`, `PERF-005`, `SEC-004`.
  - Cold export: `PERF-003`, `PERF-005`, `API-003`.
- `benchmark/commands/traceability_test.go` and `status_test.go` cover exact sets, union serialization, mixed evidence, every acceptance boundary, missing execution evidence, repeats, and deterministic-analysis-only evidence.

## Exact evidence

### Final profile and operation order

```bash
sha256sum docs/contract/benchmark-profile-v1.json
```

Result:

```text
1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34
```

`TestNormativeFirst1000OperationOrderDigest` independently serialized 1,000 lines and 28,430 bytes, including the final LF, and computed exactly:

```text
2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc
```

`TestNormativeOperationTotalsAndOrdinalRanges` enumerated all 3,600,000 global requests and proved:

- 3,420,000 namespace reads and 342,000 per subject, with every ordinal `0..3419999` covered once.
- 144,000 metadata reads and 14,400 per subject, with every ordinal `0..143999` covered once.
- 36,000 writes and 3,600 per subject, with every ordinal `0..35999` covered once.

### Deterministic write mapping

`TestNormativeWriteCoordinateFormula` checks the exact locale/non-locale formula at boundary ordinals. Reduced-shape tests exhaust complete permutation domains.

`TestReferenceWriteSequence36000NoRepeatsAndAll20Locales` proves:

- 36,000 offered writes and 36,000 unique target coordinates.
- Zero repeated targets.
- Exactly 1,800 writes in each of all 20 locales.
- Exactly 3,600 writes in each of all 10 subjects.
- All 25 applications, 4 environments, and 50 namespaces represented.
- Coverage fraction `0.0018` and `full_dataset_coverage=false`.
- `observed_run=false`; this is mapping arithmetic, not execution evidence.
- Permutation identity `54d086bbbe4d0f3b6e8238f2c64c86d8a7a1d1cd349a0e6229521ec852979607`.
- Deterministic coordinate hash `03464fb1a7aa1cd0b4e13417b843fa8b5e6c8828ecab48d44772e54b91591aec`.

### Recorder mechanics — not an observed benchmark

Synthetic record-stream tests validate the recorder and its attempted/completed separation; they are not a real runner or backend run.

- First-1,000 records produce 950/40/10 read/metadata/write ordinal coverage.
- A complete synthetic 3.6-million-record stream satisfies `HasCompleteReferenceShape`, with 3,420,000 reads, 144,000 metadata reads, and 36,000 writes.
- The 36,000-write recorder test has 36,000 attempted and completed unique coordinates, zero repeats, 1,800 attempted/completed writes per locale, and 3,600 per subject.
- Recorder coordinate-set hash: `5dc0628f725a47ce62d8e86129e62e0bfe8eecf8beaa40b4a7776e776cdca94e`.
- Incomplete and duplicate records remain visible separately in attempted/completed counts and repeat counts. Zero write ordinal is preserved as `"writeOrdinal":0`.

Sequence evidence is preserved in `/tmp/opencode/adapter-final-sequence-evidence.log`.

### Final native reference report

Command:

```bash
go run ./cmd/benchmark dataset_validation \
  -output=/tmp/opencode/adapter-final-confirmed-reference.json
```

Result: exit 1, with report SHA-256 `def43649e8376b3ecc7b84938f9d2fe90b79b7fe82334086fabe83fb2b5d91c5`.

The report deliberately separates evidence boundaries:

- `status="not_evaluated"` and `acceptance_status="not_evaluated"`.
- `dataset_content_status="valid"` and `profile_conformance_status="valid"`.
- `product_schema_status="not_confirmed"`.
- `acceptance_eligible=false` and `performance_status="not_measured"`.
- Independent scan: 20,000,000 present/non-empty values, 250,000 logical keys, and 20,000,000 initial-revision values; `manifest_counts_match=true`.
- Declared dataset fingerprint `70b724a328867363c9a8f1c4e0452ad815ef8225fb4a3b09231c30bd037005d4` is metadata only; independent profile fingerprint is `496a0d5eabae97a78e4163873cc3cb7aa0448423d4251bad9290c92b79f4544a`.
- Deterministic write coverage has 36,000 unique targets, zero repeats, exact subject/locale counts, `observed_run=false`, no execution-coverage attachment, and `full_dataset_coverage=false`.

Thus valid dataset content did not produce a passing process exit or reference-valid report.

### Formatting, race, vet, and lint

Final owned-package commands:

```bash
gofmt -l benchmark/datasetadapter benchmark/commands benchmark/smoke cmd/benchmark
go test -race -count=1 ./benchmark/datasetadapter ./benchmark/commands ./benchmark/smoke ./benchmark/runner ./cmd/benchmark
go vet ./benchmark/datasetadapter ./benchmark/commands ./benchmark/smoke ./benchmark/runner ./cmd/benchmark
.tmp/tools/golangci-lint run --config .github/golangci.yml \
  ./benchmark/datasetadapter/... ./benchmark/commands/... ./benchmark/smoke/... \
  ./benchmark/runner/... ./cmd/benchmark/...
```

Results:

- `gofmt -l`: no output for these paths.
- Race: pass for `datasetadapter` (24.028s), `commands` (1.022s), `smoke` (1.012s), and `runner` (1.562s); `cmd/benchmark` compiled with no test files.
- `go vet`: exit 0, no diagnostics.
- Targeted golangci: exit 0, `0 issues`. An earlier `cjson_adapter.go` selector finding was resolved by its owner. `cjson_view.go` received formatting-only alignment changes after inspection; no CJSON logic was changed by this increment.

### Native smoke and report adaptation

- Dataset smoke: `/tmp/opencode/adapter-final-profile-dataset-smoke.json`; exit 0, `status="mechanics_valid"`, separately valid dataset content, product schema unconfirmed, acceptance ineligible, performance not measured.
- Benchmark mechanics smoke: `/tmp/opencode/adapter-final-profile-benchmark-smoke.json`; exit 0, `status="mechanics_valid"`, 200/200 operations completed with zero operation/contract errors. Raw directory: `/tmp/opencode/i18n-benchmark-smoke-2749829609`. This is a synthetic in-process double, not real SQLite.
- Report adapter smoke input: `/tmp/opencode/adapter-final-smoke-common.json`; adapter exit 1, `status="failed"`, `outcome="native_failed"`, `reference_evidence=false`.
- Report adapter reference input: `/tmp/opencode/adapter-final-reference-common.json`; adapter exit 1, `status="failed"`, `outcome="native_failed"`, `reference_evidence=false`.

The adapter currently classifies `mechanics_valid` as `native_failed`, not `mechanics_completed`. This is conservative and cannot produce a pass, but explicit mechanics classification remains an adapter-owner interface need.

### Full `make test`

Latest result: exit 2. Web format/lint/tests/build and all owned race packages passed. The remaining failure is infrastructure, not a mapping/test failure:

```text
benchmark/backendsmoke.TestFixtureDualBackend:
PostgreSQL is mandatory: postgres_dsn_required: set I18N_CONFORMANCE_POSTGRES_DSN
```

No PostgreSQL DSN is configured. No synthetic DSN or backend label was substituted, and no PostgreSQL acceptance is claimed. Earlier formatting and script-executable blockers were resolved by their owners before this run.

## Remaining cross-owner interfaces and blockers

1. **Runner raw evidence and attachment:** `RawSample` now carries global sequence, operation ordinal, subject/superblock fields, coordinate components, and good status. It still needs explicit `writeOrdinal` and target `completed` fields (or direct emission of `datasetadapter.OperationCoverageRecord`). The runner's richer `CoverageEvidence` must be attached to native reference acceptance and cross-checked with independent raw records; deterministic analysis is not a substitute.
2. **Revision-aware reads:** static expected hashes remain invalid after mutations. Cold export and sustained reads need an atomic expected-state interface containing `contentRevision`, `structureRevision`, `exportStructureHash`, ETag, media type/encoding, and canonical payload evidence.
3. **Product schema/HTTP:** concurrent CJSON codec files are not yet wired into reference eligibility or a real product service. Structured schema/golden evidence, independent actual streamed-response validation, and canonical Accept media type/schema must be integrated and verified by their owners. Legacy benchmark mechanics must not be relabeled as product CJSON.
4. **Identity provenance:** genuine run-specific timestamped ULIDs, real target/backend/hardware identity, and independent observed-run provenance remain required. Structural counts and boolean flags alone are insufficient.
5. **Real storage and large operations:** isolated real SQLite/PostgreSQL adapter smoke, fixed initial-state resets, three warm-ups, exact target-only translation matrices, provider/receipt/revision bindings, durable events, real compaction, and independent post-compaction desired-state verification remain unimplemented here.
6. **Infrastructure:** full `make test` requires a real PostgreSQL DSN. Performance and memory acceptance remain `not_measured`/`not_evaluated` until real evidence exists.

The final profile is frozen at the hash above. Any later amendment requires a new atomic profile hash, operation-order digest, identity migration, and fresh independent evidence; earlier artifacts must not be reused as normative proof.