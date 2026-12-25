# ADR 0062: P7-005 tiered retention and compaction (OPS-005, API-008, TR-007, RT-002, DFF-004)

- **Status:** Decided (implementing agent, 2026-12-24)
- **Date:** 2026-12-24
- **Tasks:** P7-005
- **Requirements:** API-008, OPS-005, RT-002, TR-007, DFF-004
- **Depends on:** P4-003 (preview receipts, ADR-0053), P5-001 (change feed, ADR-0060), P6-003 (job state, ADR-0061), P1-005/P2-012 (audit appender, ADR-0019/0037)

## Context

OPS-005 defines tiered retention defaults: preview-receipt validity fixed at 15 minutes (never extended by record retention); idempotency metadata and bounded result summaries at 400 days; job results at 30 days (must not exceed idempotency retention); realtime replay at 7 days; audit metadata at 400 days; presence ephemeral. API-008 requires expired keys to return 410 without re-execution. TR-007 requires that at or after job-result expiry but before idempotency expiry, the same key returns the original job ID/state with `resultExpired=true` and no provider calls, with idempotency 410 taking precedence at equal boundaries. RT-002 requires compaction to force correct resync behavior.

## Decisions

### D-01 — Retention configuration with validated ordering (`internal/retention`)

`retention.Config` carries the four configurable retention periods (idempotency, job-result, replay, audit) with OPS-005 defaults (400d/30d/7d/400d). `Validate()` rejects negative periods and an idempotency retention shorter than the job-result retention; equality is valid; there is no maximum (a 4,000-day configuration is accepted per the addendum). Receipt validity is a constant (`ReceiptValidity = 15m`), not a configuration field — it can never be extended.

### D-02 — Expiry evaluation with exact boundaries and precedence

`Config.EvaluateExpiry(now, ulidTimestamp, hasJobResult)` returns one of three decisions:
- `ExpiryValid` — within both retentions.
- `ExpiryJobResultExpired` — at or after job-result expiry but before idempotency expiry: return the original job ID/state with `resultExpired=true`, no provider calls (TR-007).
- `ExpiryIdempotencyExpired` — at or after idempotency expiry: return 410, never re-execute (API-008). Takes precedence at equal boundaries (TR-007).

Boundaries are exact: `now >= expiry` means expired. The ULID timestamp is the key's creation time (API-008).

### D-03 — Compaction preserves high-water marks

`Compactor.CompactOutbox` deletes outbox events older than the replay retention but NEVER deletes `outbox_streams` high-water rows (ADR-0017 §7.2). Subscribers whose positions fall behind the oldest retained event detect compaction through `changefeed.ErrCompacted` and resynchronize from a snapshot (RT-002) — compaction forces correct resync, never a silent gap.

### D-04 — Presence is ephemeral, not retention-governed

Presence (RT-004) is removed on disconnect/expiry and has no configurable retention. It is deliberately absent from `retention.Config` — the realtime hub's TTL-based expiry (ADR-0060 D-06) is the only presence lifecycle.

## Alternatives considered

- **Configurable receipt validity**: rejected — DFF-004/OPS-005 fix receipt validity at 15 minutes; making it configurable would allow operators to extend stale-review windows, defeating the receipt's purpose.
- **Maximum retention caps**: rejected — the addendum explicitly approves no maximum; a 4,000-day configuration must be accepted.
- **Deleting high-water rows during compaction**: rejected — ADR-0017 §7.2 prohibits it; without the high-water mark, new appenders would reuse sequences and break replay ordering.

## Verification

- `go test ./internal/retention/...` — 5 unit tests covering defaults, ordering validation, expiry boundaries, precedence, fixed receipt validity.
- `make conformance SUITE=retention_compaction` — 9 cases covering OPS-005 defaults, ordering, expiry semantics, receipt validity, compaction safety.
