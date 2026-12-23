# P0 runner remediation — stable increment

Date: 2026-12-22  
Scope: `benchmark/runner/**` and `benchmark/httpadapter/**` only.

## Integrity statement

No product server, real SQLite/PostgreSQL backend, reference hardware, five-minute warm-up, 60-minute sustained run, or real large-operation acceptance run was performed. All fault-injection tests and direct smoke reports are mechanics evidence only. They do not establish performance acceptance.

The final direct smoke report has `mode="smoke"`, `status="mechanics_valid"`, `synthetic=true`, `acceptance_eligible=false`, and `performance_status="not_measured"`. Reference eligibility remains fail-closed while independent identity, kernel, raw-artifact, memory, warm-up, revision, ULID, and realtime evidence is absent.

ADR-0015, ADR-0020, and `docs/contract/benchmark-profile-v1.json` were used as the load/timing/compaction baseline. The final atomic profile is version `2026-12-22`, SHA-256 `1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`. Its normative first-1,000 serialization is 1,000 lines/28,430 bytes with SHA-256 `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`. Independent Perl serialization reproduced both the byte count and digest; `sha256sum` reproduced the profile hash. No separate review-findings file was present; the review bullets supplied in the coordinator conversation were the remediation baseline.

## Stable correctness changes

### Cold export

`cold_export.go` had a coordinated stabilization handoff. After that handoff it was not edited or reverted by this agent. The current integrated implementation and `cold_export_stabilization_test.go` establish:

- Ten HTTP 500s, ten timeouts, and ten malformed payloads remain in raw nearest-rank samples but cannot produce eligibility or a performance pass.
- Exactly ten good exports, valid reset/request/contract/kernel evidence, and no reset/request/export/timeout errors are required by the eligibility expression.
- Invalid reference reset evidence aborts before the export call.
- Timeout samples are non-good and visible as errors.
- Percentile input uses one client-observed basis; synthetic/client/kernel values are not intentionally mixed.
- Requirement IDs are exactly `PERF-003`, `PERF-005`, `API-003`.

Concrete service/database boot identity, verified cache emptying, correlated kernel proof, and snapshot-materialization evidence remain explicit `not_evaluated` blockers rather than being inferred from comments or booleans.

### Sustained schedule and accounting

- Reference configuration emits the final 1,000-request superblock. `subject = globalRequestOrdinal % 10`; `subjectRequestOrdinal = floor((globalRequestOrdinal % 1000) / 10)` selects residues 0–94 namespace, 95–98 metadata, and 99 write. Operation selection never uses `globalRequestOrdinal % 100`.
- Reference configuration is pinned to profile version/SHA above, 512 bounded clients, and a 10 s request timeout. The independent fast smoke shape is 100 requests/interval with 95/4/1 and is explicitly labeled `non-normative-small-smoke`; normative mechanics tests opt into `normative-1000-superblock` separately.
- A fixed worker pool replaced goroutine-per-offer/semaphore postponement. Client acquisition is nonblocking. Saturation synchronously emits an `offered_load_failure` raw record with zero `StartedAt`; it is not dispatched later as an HTTP operation.
- Request deadlines are based on the scheduled offer, and request construction uses the same deadline. Every timeout is non-good and counted as failed/error.
- Additive accounting distinguishes scheduled, dispatch-attempted (`Offered`), accepted/dispatched, started, completed, good, failed, timed-out, and saturation-failed operations. `Dispatched` means accepted by the bounded pool, not proof of an HTTP socket write.
- Latency percentiles use client-observed values only; server timing remains separate raw evidence.
- Requirement IDs are exactly `PERF-002`, `PERF-004`, `PERF-005`, `SEC-004`.

Fixed-window versus post-drain goodput is not yet separated; this remains a metrology blocker below.

### Additive ordinal interface

The coordinator-sequenced additive interface in `types.go` is:

```go
type OperationSequence struct {
    GlobalSequence        uint64 `json:"global_sequence"`
    OperationOrdinal      uint64 `json:"operation_ordinal"`
    SubjectOrdinal        uint64 `json:"subject_ordinal"`
    SuperblockOrdinal     uint64 `json:"superblock_ordinal"`
    OrdinalInSuperblock   uint64 `json:"ordinal_in_superblock"`
    SubjectRequestOrdinal uint64 `json:"subject_request_ordinal"`
}

type OperationOrdinalRequestFactory interface {
    NewRequestAtOrdinal(context.Context, Operation, OperationSequence) (Request, error)
}
```

The existing `RequestFactory` remains for smoke compatibility. Reference sustained execution requires the additive interface. Ordinals are assigned at the scheduled offer, before concurrent construction. Empty returned subjects receive the decimal `globalSequence % 10` subject ordinal; a factory-supplied subject is preserved.

The dataset adapter owner completed the required aliases:

```go
type OperationSequence = runner.OperationSequence
type OperationOrdinalRequestFactory = runner.OperationOrdinalRequestFactory
```

A compile-time assertion that `*datasetadapter.Factory` satisfies `runner.OperationOrdinalRequestFactory` passed. This alias is necessary because structurally identical named parameter types do not satisfy Go interfaces.

The reference run offers **36,000 writes** (`3600 * 1000 * 1%`), not 3.6 million and not full 20-million-value coverage. The adapter owner’s `TestReferenceWriteSequence36000NoRepeatsAndAll20Locales` passed: 36,000 unique targets, zero repeats, all 20 locales represented, coverage fraction 0.0018, and `ObservedRun=false`. This is deterministic sequence analysis, not observed-run or full-dataset coverage evidence.

### Final superblock proof and actual coverage

- Global formulas are namespace `superblock*950 + subjectRequest*10 + subject`, metadata `superblock*40 + (subjectRequest-95)*10 + subject`, and write `superblock*10 + subject`. Writes occur at global position `superblock*1000 + 990 + subject`.
- A bitset-backed test iterated all 3,600,000 allocations and proved overall 3,420,000 namespace/144,000 metadata/36,000 writes; per-subject 342,000/14,400/3,600; unique contiguous ranges namespace 0..3,419,999, metadata 0..143,999, and writes 0..35,999; and 3,600 distinct per-subject write ordinals for every subject.
- The first-1,000 golden test proves 950/40/10 overall and 95/4/1 for every subject, the exact 28,430-byte serialization and digest, and a counterexample at global 99 that rejects the withdrawn `globalRequestOrdinal % 100` rule.
- `RawSample` now publishes subject, subject ordinal, operation ordinal, superblock ordinal, ordinal in superblock, and subject request ordinal. Raw records are reconciled by global sequence because concurrent completion order is not offered order.
- `CoverageEvidence` and `SubjectCoverage` separately publish offered, target-attempted, target-completed, and good counts. Offered includes saturation/construction failures; attempted starts immediately before `Target.Do`; completed follows `Target.Do`. Write evidence includes unique/repeated ordinals and coordinates, locale/subject/application/environment/namespace/key counts, and attempted/completed coordinate hashes.
- The former subject-9 skew is resolved by the final ADR-0020/profile rule. Rate limits, dataset shape, and performance targets were not changed.

### WebSocket and raw evidence

- Empty WebSocket scope evidence is rejected. Unexpected disconnects reduce the current connected/authorized gauge instead of leaving a cumulative count mislabeled as current.
- Expected deliveries derive from committed write sequences and the configured subscription count, not `ExpectedWSRecipients` attested by the target.
- A per-client seen set distinguishes any duplicate from unseen out-of-order delivery. Final missing deliveries are derived from the committed set and seen set, so `[1,1]` cannot satisfy an expectation of `[1,2]`.
- Final per-client high-water marks and unique seen counts are checked internally. structured initial-replay proof, committed event-ID correlation, and per-client published evidence remain blockers.
- Raw WebSocket write and client close errors join the run error. Operation and WebSocket raw counts/hashes are reconciled; partial sidecars have `Included=false`.
- `RawWriter` now persists JSON marshal failures as well as write/hash failures. Subsequent writes return the sticky error.

### HTTP adapter

- Builder-supplied `Accept` values, including media-type/schema/profile/charset parameters, are preserved byte-for-byte. `CanonicalMediaType` is only the default when `Accept` is absent.
- Every operation explicitly requests identity encoding. A `response.Uncompressed` result is rejected before decoding or hashing, preventing transparently decoded bytes from being labeled exact-wire evidence.
- Existing decoder, drain, response-body close, status, streaming count, and hash error paths remain intact.

### Large operations

- `MaintenanceTimeout` now bounds verification, durable-event, compaction, and fresh-size calls, with prompt cancellation and errors joined into `runErr`.
- Zero-byte post-compaction database sizes are rejected.
- Eligibility requires successful applies and complete prepare/apply/lock/temp/compaction/fresh-size/atomicity/event evidence, plus exact raw samples and configured/identity backend equality.
- Requirement IDs remain operation-specific: copy `DFF-006` + applicable PERF IDs; exact replace `DFF-006` + `DFF-007` + applicable PERF IDs; auto translation `TR-005` + applicable PERF IDs.

Three disposable warm-ups, identical hashed initial state, staged manifests/revisions/policy bindings, real backend compaction/fresh-load proof, post-compaction desired-state verification, run-fresh ULID/nonces, and same-run memory remain explicit blockers.

## Additive report compatibility

Existing run function signatures and adapter interfaces were preserved. Additive report fields were added for sustained accounting:

- `IntervalEvidence`: `Scheduled`, `Started`, `Good`, `Failed`, `Timeouts`, `SaturationFailures`.
- `OperationSummary`: `Scheduled`, `Dispatched`, `Started`, `Failed`, `SaturationFailures`.
- `SustainedSummary`: `TotalScheduled`, `TotalDispatched`, `TotalStarted`, `TotalFailed`, `Coverage`, `SubjectCoverage`.
- `SustainedConfig`: `ProfileVersion`, `ProfileSHA256`, `First1000SHA256`, `ScheduleShape`.
- `DatasetIdentity`: `ProfileSHA256`.
- `OperationSequence` and `RawSample`: superblock ordinal, ordinal in superblock, and subject request ordinal; raw samples also publish subject and operation ordinals.
- New `profile.go` and `coverage.go` implement the pinned schedule and actual coverage tracking; `profile_test.go` contains the golden/full-run proofs.

These additions change JSON output and raw-report digests. Wrapper owners should validate the common requirement catalog and consume the new fields without removing the existing `Offered`, `Errors`, and timeout fields.

## Fault-injection and sequence evidence

New or integrated tests cover:

- Ten cold HTTP 500s, timeouts, malformed payloads, invalid reset/error reset, and invalid kernel timing.
- Persistent raw marshal/write failures and partial-sidecar rejection.
- Blocked sustained request construction and blocked `Do`; all timeouts are non-good/errors with raw durations retained.
- Sticky timing errors kept separate from operation goodput.
- Duplicate-versus-missing WebSocket delivery, underreported recipients, empty scope evidence, and raw WebSocket writer failure.
- A 5 ms large-maintenance deadline against an 80 ms blocking probe.
- Exact first-1,000 digest/order, all 3.6 million global operation ordinals, per-subject totals, no-repeat writes, stale-profile rejection, and raw sequence evidence.
- Reference 512-client/10 s configuration and immediate fixed-pool saturation with separate interval and offered/attempted/completed counters.
- Independent 100-request small-smoke shape versus explicitly labeled normative 1,000-request mechanics shape.
- Canonical `Accept` parameter preservation and transparent-decompression rejection.

## Exact verification results

All commands were run from `/Users/sempeters/Projects/personal/i18n` with Go 1.27.5.

| Command | Result |
|---|---|
| `gofmt -l benchmark/runner benchmark/httpadapter` | Exit 0; no output |
| `go test -count=1 ./benchmark/runner ./benchmark/httpadapter` | Pass, including final profile and full-run proofs |
| `go test -race -count=1 ./benchmark/runner ./benchmark/httpadapter` | Pass; latest observed `1.485s` and `1.017s` |
| `go vet ./benchmark/runner ./benchmark/httpadapter` | Exit 0; no output |
| `.tmp/tools/golangci-lint run --config .github/golangci.yml ./benchmark/runner ./benchmark/httpadapter` | `0 issues.` |
| `go test -run '^$' ./benchmark/... ./cmd/benchmark/...` | All consumer packages compiled after the commands owner’s import fix |
| `go test -count=1 -run '^TestNormativeFullRunOrdinalsAndSubjectTotals$' ./benchmark/runner` | Pass; observed `0.052s` |
| Golden first-1000, normative runner coverage, and stale-profile tests | Pass; observed `0.024s` |
| `go test -count=1 ./benchmark/datasetadapter` | Pass; latest observed `1.373s` |
| `go test -count=1 -run '^TestReferenceWriteSequence36000NoRepeatsAndAll20Locales$' ./benchmark/datasetadapter` | Pass; latest observed `0.022s` |
| Independent Perl first-1000 serialization | Digest `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc`; 28,430 bytes |
| `sha256sum docs/contract/benchmark-profile-v1.json` | `1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34` |
| Ordinal interface compile-time assertion | Exit 0 after the adapter alias handoff |

Final direct smoke command:

```bash
go run ./cmd/benchmark benchmark_smoke \
  -work-dir=/tmp/opencode \
  -output=/tmp/opencode/p0-runner-superblock-smoke-final.json \
  > /tmp/opencode/p0-runner-superblock-smoke-final.stdout.json
```

Result: exit 0. Report: `/tmp/opencode/p0-runner-superblock-smoke-final.json`.  
Raw artifact directory: `/tmp/opencode/i18n-benchmark-smoke-205828566`.

The report status is `mechanics_valid`, with scope `smoke-mechanics-only-not-reference-acceptance` and `schedule_shape="non-normative-small-smoke"`. Both synthetic backend legs report 200/200 scheduled/offered/dispatched/started/completed/good operations, zero failed/timeout operations, 20/20 expected WebSocket events with zero gaps/duplicates/out-of-order events, ten cold samples, and ten runs for each large-operation smoke double. Each leg publishes offered/attempted/completed writes as 2/2/2, two unique attempted/completed coordinates, and zero repeats. Memory remains synthetic and `not_eligible`. The separate `TestNormativeSuperblockRunnerCoverage` mechanics test, not this small smoke report, exercises the final 1,000-request superblock.

## Remaining blockers and cross-owner interfaces

1. **Fixed-window/drain metrology:** publish goodput over the fixed offer window separately from drain and overall goodput. Add kernel-only percentile output and per-sample `TimingError` publication without mixing timing bases. Normalize remaining bare `time.Duration` JSON field names to explicit units through a coordinated serialization change.
2. **Independent identity and artifacts:** attach independent target/factory/profile/hardware verification and independent raw file count/hash verification. Self-attested identity is insufficient.
3. **Kernel/cold proof:** correlate request ID, connection ID, header-parse record, final-write offset/length, expected response bytes, and framing. Reject short/nonfinal/uncorrelated writes. Attach old/new service and database boot IDs, cache-generation/empty proof, and snapshot materialization timestamps, revision vector, temporary-storage, transaction-release, and cleanup evidence.
4. **Memory:** attach same-run raw load+idle collections and evaluations with run ID and exact window boundaries. Sustained reference load requires exactly 3600 valid one-second samples, including 10/3599/3600/3601 boundary rejection tests, plus valid idle cooldown/sample evidence. Missing evidence remains `not_evaluated`.
5. **Warm-ups and large state:** attach five-minute disposable sustained warm-up/reset evidence and three disposable large-operation warm-ups. Add identical initial-state hashes, staged input/manifest hashes, receipts/revisions/locale-key matrices/provider-policy bindings, real compaction and equivalent fresh-load procedures, and independent post-compaction content/revision verification.
6. **ULID replay prevention:** attach an auditable fresh run nonce, timestamp-valid product ULIDs, uniqueness across every attempt, and independent cross-run replay rejection.
7. **Revision-aware reads:** replace static precomputed post-mutation hash assumptions with an atomic expected-state provider containing content/structure revisions, revision-vector hash, export-structure hash, and actual ETag evidence. Payload SHA-256 is not an API-002 ETag.
8. **Realtime proof:** attach authenticated subject/granted-scope evidence, committed event IDs and event scope, initial replay position, final per-client high-water marks, and per-client raw/unique/duplicate/missing counts for publication.
9. **Downstream dataset/adapter identity:** populate `DatasetIdentity.ProfileSHA256` with the final hash and complete the authorized dataset hash migration. The final small-smoke report still shows an empty runner identity `profile_sha256`; reference mode correctly rejects it. Do not infer or backfill that hash from the target's self-attestation.
10. **Wrapper/catalog:** coordinate common requirement-ID validation, new accounting/coverage fields, and memory finalization. The commands owner’s import fix is integrated and the full consumer compile now passes. No scripts, docs, adapter, memory, smoke, command, or wrapper files were edited by this agent.

Until these interfaces and real adapters exist, reference reports must remain ineligible and performance status must remain `not_measured` or an observed failure, never a synthetic pass.
