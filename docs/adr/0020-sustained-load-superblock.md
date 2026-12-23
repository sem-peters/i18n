# ADR 0020: Sustained-load superblock and per-subject mix

- **Status:** **Supersedes only the load-distribution mechanics in ADR 0012 and ADR 0015.** ADR 0019 remains controlling for all other subjects. PERF-002 targets, offered rate, rate limits, and dataset shape are unchanged. The API owner published atomic `profileVersion` **2026-12-22** by atomic rename: profile SHA-256 **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34** and first-1,000 digest **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc** (1,000 lines / 28,430 bytes). Independent coordinator verification matched line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`.
- **Date:** 2026-12-22
- **Requirements:** PERF-002, PERF-005, SEC-004; specification section 14 item 8
- **Tasks/Evidence:** P0-006, P0-008, and P9-003 are task references only, not requirement-completion claims.

## 1. Why the 100-request block is incompatible

The previous block assigned operation by `globalRequestOrdinal % 100` and subject by `globalRequestOrdinal % 10`. Because 100 is divisible by 10, operation and subject are coupled:

| Subject | Namespace reads | Metadata reads | Writes | Required mix |
|---|---:|---:|---:|---|
| 0–4 | 100% | 0% | 0% | 95% / 4% / 1% |
| 5–8 | 90% | 10% | 0% | 95% / 4% / 1% |
| 9 | 90% | 0% | 10% | 95% / 4% / 1% |

The overall block still contains 95 reads, 4 metadata reads, and 1 write, but **every write goes to subject 9**, metadata goes only to subjects 5–8, and no subject has the required 95/4/1 mix. This contradicts ADR 0012's per-subject offer of 100 requests/s with 95 canonical namespace reads, 4 metadata reads, and 1 write. Preserving only the aggregate percentage is insufficient.

## 2. Superseding 1,000-request superblock

Use one **1,000-request superblock** per second, containing 10 subjects × 100 requests. Preserve `subject = globalRequestOrdinal % 10` and assign operation within each subject's own 100-request residue class:

```text
superblockIndex = floor(globalRequestOrdinal / 1000)
subject         = globalRequestOrdinal % 10
subjectResidue  = floor(globalRequestOrdinal / 10) % 100

subjectResidue 0–94  => canonical uncompressed-JSON namespace read  (95)
subjectResidue 95–98 => metadata read                              (4)
subjectResidue 99    => single-value write                         (1)
```

Every subject appears once at every residue `0..99` in each superblock. Therefore:

- Each superblock has **950 namespace reads, 40 metadata reads, and 10 writes** overall.
- Each subject receives **100 requests/s with exactly 95 namespace reads, 4 metadata reads, and 1 write per second**.
- The 1 ms open-loop schedule, 1,000 requests/s overall, ten API-key subjects, and 100 authorized WebSocket connections are unchanged.

This is a delegated load-distribution clarification under specification section 14 item 8. It does not change PERF-002's 95/4/1 mix, 60-minute duration, latency/error/memory targets, dataset shape, or any token-bucket value. Each subject remains at 100 requests/s overall, 95 requests/s for exports, and 1 write/s, below the existing 100/export and 10/write bucket rates.

## 3. Operation ordinals and target assignment

Operation-specific ordinals remain independent of the subject residue:

- `namespaceReadOrdinal` increments only for namespace reads and drives round-robin namespace target assignment using the all-present/nonempty 4,000-value view.
- `metadataReadOrdinal` increments only for metadata reads and drives metadata target assignment.
- `writeOrdinal` increments only for writes and drives the deterministic mixed-radix mapping across all 20,000,000 coordinates with **no repeats** during the offered run. Values remain `benchmark-write-<writeOrdinal>` with base revision `"1"`.

The confirmed inclusive global ordinal ranges are **namespace `0..3,419,999`** (3,420,000 reads), **metadata `0..143,999`** (144,000 reads), and **writes `0..35,999`** (36,000 writes). Each subject independently has **3,600 writes**.

The write sequence contains all 20 locales. Actual coordinate coverage and per-locale counts are published separately; full coordinate coverage is not claimed.

## 4. Binding arithmetic

One superblock occurs per second. Over 3,600 seconds there are 3,600 superblocks:

| Measure | Overall | Per subject |
|---|---:|---:|
| Requests | 3,600,000 | 360,000 |
| Canonical namespace reads | **3,420,000** | **342,000** |
| Metadata reads | **144,000** | **14,400** |
| Single-value writes | **36,000** | **3,600** |

Per superblock, the corresponding values are 1,000 requests, 950 namespace reads, 40 metadata reads, and 10 writes overall; and 100 requests, 95 namespace reads, 4 metadata reads, and 1 write per subject.

**Coordinator-confirmed correction:** the totals above are binding and replace the earlier undercounted figures, which are withdrawn and must not be published in the profile or runner evidence. The confirmed global ordinal ranges and per-subject write count are stated in section 3.

## 5. Published profile identity and independent verification

The API owner published atomic `profileVersion` **2026-12-22** by **atomic rename** with:

- Profile SHA-256: **1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34**
- First-1,000 digest: **2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc**, covering **1,000 lines / 28,430 bytes**

Independent coordinator verification matched the **line/byte count, digest, per-subject totals, 36,000 unique writes/coordinates, all 20 locales, and `gcd=1`**. These identities are recorded as reported evidence; the ADR owner did not edit the machine profile or independently recompute its digest.

The published migration fields are:

```json
{
  "superblockRequests": 1000,
  "subjectAssignment": "globalRequestOrdinal % 10",
  "subjectResidueAssignment": "floor(globalRequestOrdinal / 10) % 100",
  "operationAssignment": "residue 0-94 namespace read, 95-98 metadata read, 99 single-value write within each subject residue class",
  "operationOrdinals": "independent namespaceReadOrdinal, metadataReadOrdinal, and writeOrdinal drive target assignment and no-repeat write mapping",
  "namespaceReadOrdinalRange": {"min": 0, "max": 3419999},
  "metadataReadOrdinalRange": {"min": 0, "max": 143999},
  "writeOrdinalRange": {"min": 0, "max": 35999}
}
```

Downstream evidence must preserve `per_subject_mix_95_4_1`, `superblock_950_40_10`, `writes_not_confined_to_subject_9`, `write_ordinals_no_repeat_36000`, `operation_ordinal_ranges`, `per_subject_write_count_3600`, and separate actual coordinate/locale coverage publication. A direct arithmetic check of the first superblock confirmed 95/4/1 for every subject and 950/40/10 overall; the previous block confines its only write to subject 9. This ADR edit records the API owner's publication and the independent coordinator's verification only; no new runner execution was performed by the ADR owner, and previously reported parse/schema failures are not cleared without independent rechecking.
