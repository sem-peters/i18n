# ADR 0015: Benchmark distributions, load model, and compaction

- **Status:** **ADR 0015 and `benchmark-profile-v1.json` remain normative under ADR 0019 as controlling handoff. Current root generator nonconformance blocks acceptance; generator, tests, catalog, and fingerprints must conform or remain blocked.** ADR 0017 is non-normative background. A different dataset requires an explicit superseding ADR and compatibility amendment. **ADR 0020 supersedes only offered-load distribution mechanics. The API owner published atomic `profileVersion` 2026-12-22 by atomic rename: profile SHA-256 1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34 and first-1,000 digest 2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc (1,000 lines / 28,430 bytes). Independent coordinator verification matched line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`.**
- **Date:** 2026-12-21
- **Requirements:** PERF-001–PERF-005, DFF-006, TR-005; specification section 14 item 8

## Context

The fixed dataset shape and performance targets are meaningless unless value sizes, key lengths, offered load, warm-up, and database-size compaction are reproducible. Cache or compaction choices must not hide required work.

## Decision

The normative machine-readable profile is `docs/contract/benchmark-profile-v1.json`. The generator and runners must record its schema version and seed with every raw result.

### Fixed reference shape

Generate exactly 25 applications × 4 linear environments × 50 namespaces × 200 logical keys per namespace × 20 locales. The same 10,000 logical keys per application exist in each of its four environments, yielding 200,000 present, nonempty values per environment and 20,000,000 overall. A namespace read contains 4,000 values. Missing and empty cases remain in separate correctness fixtures and are never substituted into this performance dataset.

Applications are `app00`–`app24`; environments are `development`, `staging`, `qa`, `production` in that order; namespaces are `ns000`–`ns049`. The ordered locales are:

```text
en, de, fr, es, it, pt-BR, nl, pl, sv, da, fi, nb, cs, tr, ar, he, hi, ja, ko, zh-CN
```

`en` is the source, leaving exactly 19 targets for the 10,000 × 19 = 190,000-result fake-provider apply benchmark. Every locale must resolve in ADR 0008's catalog.

### Deterministic values and keys

Use seed string `i18n-reference-v1|2026-12-21|0x5eedc0de`. For each value, compute SHA-256 over the exact UTF-8 string `<seed>|app=<app:02d>|env=<environmentIndex:01d>|ns=<namespaceIndex:03d>|key=<keyIndex:03d>|locale=<localeIndex:02d>`. Coordinates are zero-based and decimal with the shown minimum widths. Interpret digest bytes as unsigned big-endian integers; do not use runtime-random or Go-map iteration order.

Value byte-length buckets are selected by `digest[0] % 100`:

| Digest bucket | Share | Exact UTF-8 byte length |
|---|---:|---:|
| 0–59 | 60% | `32 + uint16(digest[1:3]) % 32` → 32–63 |
| 60–84 | 25% | `64 + uint16(digest[1:3]) % 64` → 64–127 |
| 85–94 | 10% | `128 + uint16(digest[1:3]) % 128` → 128–255 |
| 95–98 | 4% | `256 + uint16(digest[1:3]) % 256` → 256–511 |
| 99 | 1% | `512 + uint16(digest[1:3]) % 512` → 512–1023 |

Fill the exact length with deterministic ASCII from `abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 ._{}/-`, starting at `digest[3] % alphabetLength` and cycling. Thus byte length equals character length for this benchmark. Unicode, CRLF, empty, missing, markup, and invalid UTF-8 remain correctness-test concerns.

Key-length buckets use `digest[4] % 100` from a separate SHA-256 of the exact UTF-8 string `<seed>|key|app=<app:02d>|ns=<namespaceIndex:03d>|key=<keyIndex:03d>` (the environment is deliberately excluded so logical keys are shared across environments):

| Digest bucket | Share | Key length |
|---|---:|---:|
| 0–69 | 70% | 8–15 characters, offset from digest bytes 5–6 modulo 8 |
| 70–89 | 20% | 16–31 characters, offset modulo 16 |
| 90–97 | 8% | 32–63 characters, offset modulo 32 |
| 98–99 | 2% | 64–96 characters, offset modulo 33 |

The logical key ordinal is `namespaceIndex * 200 + keyIndex`. Construct the suffix `k<lowercase-base36-logicalKeyOrdinal>`. Fill the preceding characters by repeating the 62-character alphanumeric alphabet `abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789`, starting at `digest[7] % 62`, until the prefix length equals selected key length minus suffix length; concatenate prefix and suffix. The suffix guarantees uniqueness within the application namespace and the complete key matches DOM-007. Publish actual min/max/mean/percentile length reports in addition to these target buckets so implementation bugs cannot hide behind the specification.

### Offered load and think time

- Sustained load is open-loop: each one-second interval schedules exactly 1,000 requests at 1 ms offsets for 60 minutes. Client think time is **0 ms**; clients do not wait for a response before the next scheduled offer. Use 512 virtual clients with at most one outstanding request each. If no client is available, record an offered-load failure rather than dropping or postponing silently.
- ADR 0020 supersedes the former 100-request block with a **1,000-request superblock**. Preserve `subject = globalRequestOrdinal % 10` and assign `subjectResidue = floor(globalRequestOrdinal / 10) % 100`: residues 0–94 are canonical uncompressed-JSON namespace reads, 95–98 are metadata reads, and 99 is a single-value write. Each subject receives 95/4/1 per superblock and per second; each superblock contains 950/40/10 overall. Read and metadata targets rotate round-robin through their coordinates using independent operation ordinals. Namespace reads use the all-present/nonempty 4,000-value view.
- Confirmed totals over 3,600 superblocks/seconds are **3,420,000 namespace reads and 342,000 per subject; 144,000 metadata reads and 14,400 per subject; 36,000 writes and 3,600 per subject**, totaling 3,600,000 requests and 360,000 requests per subject. Confirmed inclusive global ordinal ranges are namespace **0..3,419,999**, metadata **0..143,999**, and writes **0..35,999**. Each subject independently has **3,600 writes**. Earlier undercounted figures are withdrawn and must not be published.
- The offered run performs exactly **36,000 writes** (`3600 × 1000 × 1%`), not 3.6 million and not full coverage of the 20,000,000-coordinate space. Map write ordinals `0..35999` deterministically in mixed-radix order across that full coordinate space with **no repeats during the offered run**. The 36,000-write sequence must represent **all 20 locales**. Publish actual coordinate coverage and per-locale counts separately; never claim full coordinate coverage. Every generated value starts at revision `"1"`; the write uses that base revision and the nonempty exact value `benchmark-write-<writeOrdinal>`. This avoids intentional optimistic-concurrency failures while preserving real snapshot/revision changes and does not change the PERF-002 mix or any target.

API-owner-published migration wording recorded for downstream use (the machine file is not edited by the ADR owner):

```json
{
  "superblockRequests": 1000,
  "subjectAssignment": "globalRequestOrdinal % 10",
  "subjectResidueAssignment": "floor(globalRequestOrdinal / 10) % 100",
  "operationAssignment": "residue 0-94 namespace read, 95-98 metadata read, 99 single-value write within each subject residue class",
  "namespaceReadOrdinalRange": {"min": 0, "max": 3419999},
  "metadataReadOrdinalRange": {"min": 0, "max": 143999},
  "writeOrdinalRange": {"min": 0, "max": 35999},
  "writeTargetAssignment": "Map writeOrdinal 0..35999 deterministically in mixed-radix order across all 20000000 coordinates with no repeats in the offered run; include all 20 locales and publish actual coordinate/per-locale coverage separately.",
  "writeCoverage": {
    "offeredWrites": 36000,
    "coordinateSpace": 20000000,
    "fullCoordinateCoverage": false,
    "localesRepresentedInOfferedSequence": 20,
    "actualCoordinateAndLocaleCoveragePublishedSeparately": true
  }
}
```

The API owner published atomic `profileVersion` **2026-12-22** by **atomic rename**, with profile SHA-256 **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34** and first-1,000 digest **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc** (1,000 lines / 28,430 bytes). Independent coordinator verification matched line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`. This ADR records that confirmation only; no machine profile, runner, adapter, or dataset file was edited and no new runner execution was performed by the ADR owner.

- Use the ten API-key subjects and 100 authorized WebSocket connections distribution required by ADR 0012, assigning HTTP request `globalRequestOrdinal % 10` to a subject and operation by `floor(globalRequestOrdinal / 10) % 100` under ADR 0020. Independent `namespaceReadOrdinal`, `metadataReadOrdinal`, and `writeOrdinal` sequences continue to drive target assignment and no-repeat write mapping. WebSocket clients have no think-time contribution to the HTTP offered load; delivery and replay gaps are reported separately.
- Client timeout is 10,000 ms for every HTTP request. Errors and timeouts remain in latency samples and error rates. Server namespace-read timing starts after header parsing and ends when the final response byte is handed to the kernel, excluding client think time/network download.
- Warm up sustained load for five minutes on a disposable run, reset metrics, then measure 60 minutes. Cold export has no warm-up: restart service and database and empty application caches before each of ten runs. Large operations get three disposable warm-up runs, then ten measured runs with desired state reset between runs.

### Percentiles and raw evidence

Use nearest-rank rank `ceil(p × N)` over sorted durations, with `p` as a fraction. Every ten-run p95 therefore selects sorted run 10 (the maximum). Include errors/timeouts, publish every raw sample and sorted duration, achieved goodput/offered load, concurrency, timeout handling, backend/version, hardware, seed/schema, and pass/fail calculations. Do not average away the required maximum or exclude failures.

### Database compaction for size comparisons

Compaction occurs **after** apply wall-time and write-lock measurements and before only the database-size comparison. Apply the same logical procedure to an equivalent freshly loaded desired-state database with identical migrations, indexes, and data.

- **SQLite:** quiesce and close application connections; run `PRAGMA wal_checkpoint(TRUNCATE)`, `VACUUM`, `ANALYZE`, and `PRAGMA optimize`; close cleanly. Measure main database plus any `-wal` and `-journal` bytes; exclude `-shm`, backups, and temporary staging files.
- **PostgreSQL:** quiesce writers; outside a transaction run `VACUUM (FULL, ANALYZE)` for every user table including TOAST-backed tables, then `CHECKPOINT`. Measure `pg_database_size` for the target database. Do not use a fresh-cluster estimate or exclude indexes/TOAST.

For copy, exact replace, and large translation apply, require compacted bytes / freshly loaded desired-state bytes ≤1.25, temporary storage <1 GiB per operation, and all wall/lock/memory targets independently. Compaction must never be used to improve the reported apply duration.

### Realtime compaction interaction

Realtime retention compaction is separate from database vacuum. It may remove only a durable prefix and must persist the earliest replayable sequence/high-water mark. A reconnect requesting an unavailable position receives an atomic snapshot resynchronization, never a silent gap. Realtime compaction must not delete idempotency, job-summary, receipt, or audit records governed by their own retention rules.

## Consequences

- Another operator can recreate the dataset and size comparison without interpreting ambiguous distributions.
- The ASCII performance corpus does not reduce Unicode correctness coverage.
- Open-loop client saturation and bucket failures are visible instead of being converted into artificially good latency.
- Full vacuum/checkpoint work is intentionally excluded from apply timing but fully included in the published size procedure.

## Verification required later

Validate exact dataset counts and published distributions, recreate identical hashes on both backends, prove offered load, run all raw-sample/percentile/memory calculations, and repeat post-compaction size comparisons against freshly loaded desired state. No performance target is claimed met by this ADR.
