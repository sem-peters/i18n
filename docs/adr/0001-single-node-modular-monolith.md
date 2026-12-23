# ADR 0001: Single-node deployment in one modular monolith

- **Status:** Decided for the v1 contract baseline; implementation and acceptance evidence are pending.
- **Date:** 2026-12-21
- **Requirements:** ARC-001, ARC-002, ARC-004

## Context

V1 optimizes for low-resource self-hosting, not multi-replica high availability. A distributed service split would add network, deployment, and transaction complexity while making atomic revision checks and outbox writes harder. The approved direction nevertheless requires boundaries that do not make a later HA design impossible.

## Decision

1. Ship one server process containing the HTTP API, domain services, jobs, realtime hub, embedded migrations, and embedded SPA assets. Ship `i18nctl` as a separate native binary from the same Go module.
2. Support exactly one application instance on one node, scaled vertically. Do not advertise active-active replicas, shared-nothing scaling, automatic failover, or multi-node SQLite operation.
3. Use one SQLite database by default or one PostgreSQL database when configured. The same release artifact contains both adapters; configuration selects one.
4. Keep transactional boundaries in the storage port. In particular, a content mutation, its revision changes, its idempotency outcome, its audit append, and its outbox event must commit or roll back together where those records participate in that operation.
5. Use in-memory coordination only as an optimization. Database uniqueness and durable records remain authoritative for idempotency, jobs, revisions, and replay. A restart must not cause an uncertain operation to be executed again automatically.
6. Keep module, provider, storage, and public-contract ports independent of deployment topology. A future HA ADR may introduce shared coordination or a broker, but v1 code must not claim that this alone provides HA.

## Consequences

- A single process failure interrupts service; brief restart downtime is accepted by OPS-002.
- SQLite writer serialization and PostgreSQL lock behavior remain visible in the same acceptance suites.
- Disk-backed snapshots and durable queues are required even though the hub and single-flight waiters are in memory.
- Vertical scaling has finite limits; the reference acceptance node remains 2 vCPU and 4 GiB RAM.
- A later multi-node design requires a new ADR covering fencing, clock assumptions, idempotency ownership, WebSocket delivery, and backup consistency.

## Verification required later

- Clean-node installation using the identical artifact with each backend.
- Architecture review showing one supported topology and no HA claim.
- Restart/crash tests for idempotency, jobs, outbox relay, and snapshot recovery.
- The unchanged correctness and concurrency suites on SQLite and PostgreSQL.

This ADR records a design decision only; it does not mark any requirement complete.
