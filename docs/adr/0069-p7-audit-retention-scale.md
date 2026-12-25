# ADR-0069: P7-009 audit and retention behavior at scale

- Status: Decided (P7 implementing agent, 2026-12-25); plan-owner ratification pending
- Date: 2026-12-25
- Requirements: OPS-004, OPS-005, PERF-004
- Supersedes: none
- Superseded by: none

## Context

P7-009 requires evidence that audit and retention behavior holds at scale on
the real storage backends: durable append throughput over a large hash chain,
full-chain verification time, scoped paginated reading across the whole chain,
bounded bulk representation (one parent event with counts, never duplicate
child records), correct verified-prefix compaction at scale, and bounded
memory (PERF-004). The strict cgroup memory-sampling rules belong to the P9-003
sustained-load certification; this benchmark records the heap delta across the
whole leg as PERF-004 evidence without claiming cgroup-grade measurement.

## Decision

Add the `audit_retention_scale` benchmark command
(`benchmark/commands/audit_retention_scale.go`, dispatched from
`benchmark/commands/commands.go`, wrapped by
`scripts/benchmark/audit_retention_scale.sh` so
`make benchmark SUITE=audit_retention_scale` runs it through the common
run-suite envelope validation). Each leg runs on an isolated, freshly migrated
real target (SQLite and PostgreSQL) and drives the PRODUCTION audit code paths:

1. Sustained durable append: 10,000 events (default; `-events`/`-batch`
   flags) appended in batches of 200 through `Appender.AppendTx` — one
   transaction per batch, the production append path.
2. Full-chain verification: `audit.Verify` over the whole chain; the verified
   count must equal the appended count exactly.
3. Scoped paginated reading: `audit.ListEvents` with
   `ScopeType=instance` paginated at `MaxListPageSize` (500) across the whole
   chain; at least one page must be returned.
4. Bounded bulk representation: one LARGE operation (the P9-005 reference
   shape — a 190,000-value auto-translation apply) appends exactly ONE parent
   event carrying counts (`applied_values=190000`, etc.); the benchmark
   asserts the `audit_events` row-count delta is exactly 1 (ADR-0014:
   large operations write one parent event with counts, never millions of
   child rows).
5. Verified-prefix compaction at scale: `WriteCheckpoint` then
   `CompactPrefix(N/2)`; the returned anchor checkpoint must record
   `LastCompactedSequence=N/2` and `FirstRetainedSequence=N/2+1`, and
   post-compaction `Verify` must recompute exactly the retained suffix
   (N - N/2 + 1 events including the parent event) with at least 2
   checkpoints verified.
6. Bounded memory: heap alloc delta across the leg is recorded per backend.

The envelope is a `summary.KindBenchmark` result requiring exactly one
passing SQLite leg and one passing PostgreSQL leg; any failed assertion fails
the leg and the envelope.

## Consequences

- Audit append, verify, list, and compaction behavior is now continuously
  measurable at scale on both backends through the standard
  `make benchmark SUITE=audit_retention_scale` entry point.
- Measured on the development sandbox (2026-12-25, 10,000 events):
  SQLite ~14,600 appends/s, PostgreSQL ~2,300 appends/s; full-chain verify
  ~0.1 s on both; 20 list pages at page size 500; compaction of half the
  chain ~0.13 s with exact retained-suffix verification. These numbers are
  sandbox evidence, not production capacity claims.
- The heap-delta figure is indicative only; cgroup-grade memory certification
  remains with P9-003.

## Evidence

- `make benchmark SUITE=audit_retention_scale` PASS on both backends
  (10,000 events per leg, envelope validated by run-suite.sh/summarycmd).
- Smoke run at 400 events PASS on both backends before the full run.
