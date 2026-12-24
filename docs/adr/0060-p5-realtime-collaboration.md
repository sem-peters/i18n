# ADR 0060: P5-001..P5-004/P5-006 realtime collaboration vertical slice (change feed, WebSocket hub, relay, replay/resync, presence)

- **Status:** Decided (implementing agent, 2026-12-24)
- **Date:** 2026-12-24
- **Tasks:** P5-001 (change feed), P5-002 (WebSocket subscriptions), P5-003 (hub wakeup/relay), P5-004 (replay/resync), P5-006 (presence)
- **Requirements:** RT-001, RT-002, RT-003, RT-004, AUTH-009, DOM-011, OPS-005, API-002, ARC-001
- **Depends on:** P4-005 (generic transactional outbox primitive, ADR-0050), P4-006 (atomic copy outbox integration, ADR-0055), P4-007 (canonical exact replace, ADR-0056), P2-001 (authorization engine, ADR-0028), P2-005 (fail-closed request scopes, ADR-0035)

## Context

Phase 5 generalizes the P4-005 generic transactional outbox primitive into the durable per-application change feed (RT-002/RT-003/DOM-011/OPS-005) and adds the in-memory WebSocket hub with post-commit wakeup, polling relay recovery, replay gap detection with snapshot resync, and ephemeral scope-filtered presence (RT-001..RT-004). The specification requires: every committed edit broadcast immediately (RT-001); authenticated WebSocket subscriptions filtered by current scopes with bounded durable replay and atomic snapshot resync on compaction (RT-002); ordered change-feed events inserted in the same database transaction as the content change, with post-commit hub wakeup and relay/polling fallback for missed wakeups and restart recovery (RT-003); and ephemeral, scope-filtered presence with no configurable retention (RT-004).

## Decisions

### D-01 — Change feed layer over the generic outbox primitive (`internal/changefeed`)

The P4-005 outbox primitive deliberately embeds no feature policy (ADR-0050). P5-001 adds a policy layer, `internal/changefeed`, that binds the primitive to the change-feed contract:

- **Stream identity**: one stream per application, keyed by application slug (`StreamForApplication`). The outbox per-stream sequence IS the monotonic per-application realtime replay sequence DOM-011 requires. Per-application streams are independent — unrelated applications never invalidate each other (DOM-011).
- **Typed events**: `EventValueWritten`, `EventKeyCreated`, `EventKeyDeleted`, `EventBulkUpserted`, `EventEnvironmentReplaced` — one type per pre-Phase-6 mutation type. Auto-translation events are added by P6-010. Each `Append*` method takes the caller's `*sql.Tx` and appends inside the content transaction (RT-003 atomic append).
- **Compaction detection**: `ReadFrom` compares the caller's replay position against the oldest retained sequence. A position behind the retained window returns `ErrCompacted`, forcing an atomic snapshot resync (RT-002, OPS-005). Position 0 (fresh subscriber) always replays from the oldest retained event.

### D-02 — WebSocket library: nhooyr.io/websocket v1.8.17

ARC-006 defers exact library versions to ADRs. `nhooyr.io/websocket` is selected for the WebSocket transport: it is the maintained, minimal, context-aware Go WebSocket library (the successor to the original nhooyr work, now also published as `github.com/coder/websocket`). It requires no cgo, fits the portable-binary constraint (ARC-002), and its `Accept`/`Read`/`Write` API maps cleanly onto the hub's connection model. Replacement requires a new ADR.

### D-03 — Hub architecture: in-memory registry + durable-feed relay (`internal/realtime`)

The hub (`realtime.Hub`) is the in-memory WebSocket connection registry (ARC-001 single-node v1). Two delivery paths converge on the same durable feed read:

- **Post-commit wakeup** (`NotifyCommitted`): after a content transaction commits, the caller notifies the hub with the application slug. The hub delivers new events to subscribed connections. Notification is best-effort (buffered channel, non-blocking send).
- **Polling relay** (background loop, default 2s period): periodically compares each subscribed application's durable high-water mark (`changefeed.Feed.LatestSequence`) against each connection's last-notified sequence and delivers missed events from the durable feed. This single mechanism recovers missed wakeups, process crashes between commit and notify, and restarts — because every delivery reads the durable feed, never in-memory event state (RT-003: "no uncommitted events nor committed changes without replay records").

### D-04 — Scope re-resolution on every delivery (AUTH-009, RT-002)

Subscriptions are scope-filtered at connect time AND on every delivery pass. The `ScopeResolver` port (`CanReadApplication`, `CanReadEnvironment`) is re-invoked before each delivery, so a permission revocation immediately stops unauthorized delivery without waiting for the next subscription cycle. Environment-narrowed subscriptions additionally filter events by payload environment field, failing closed on unparseable payloads.

### D-05 — Replay and resync (P5-004)

A subscriber supplies its last-seen sequence (`Subscription.AfterSequence`). The hub replays from the durable feed. When the position has been compacted (`changefeed.ErrCompacted`), the hub sends a `resync-required` control frame; the client then atomically resynchronizes from a snapshot through the existing API-002 conditional-export contract and resubscribes with a fresh position. The hub fast-forwards the connection's notified mark to the current high-water mark after sending resync-required, preventing spin on the compacted range.

### D-06 — Ephemeral presence (P5-006, RT-004)

Presence is tracked in hub memory only — never persisted, no configurable retention. Entries carry a TTL (default 90s) and are removed on disconnect, leave, or expiry. `JoinPresence` and `Presence` re-resolve scopes through the `ScopeResolver`, so presence is scope-filtered: a caller only sees presence for environments it can currently read. One entry per subject per (application, environment, namespace) scope; a re-join refreshes the expiry.

### D-07 — Test connectivity without real WebSockets

The hub's internal `conn` guards every `ws` access with a nil check, and `realtime/testhelpers.go` exposes `TestConn`/`RegisterTestConn`/`DeliverAppForTest`/`SetLastNotifiedForTest` so conformance and unit tests drive the delivery logic deterministically without a real WebSocket transport. Production `ServeWS` performs the real `websocket.Accept` upgrade after scope validation.

## Alternatives considered

- **Embedding change-feed policy in the outbox primitive**: rejected — ADR-0050 explicitly keeps the primitive generic; the policy layer separation preserves that boundary and lets P6-010 add auto-translation event types without touching the primitive.
- **Delivering events from in-memory hub state**: rejected — only the durable feed is read for delivery, so crash/restart recovery and missed-wakeup recovery are the same code path and no uncommitted event can ever be delivered (RT-003).
- **Persisting presence**: rejected — RT-004 requires ephemeral presence with no configurable retention; in-memory with TTL expiry is the only compliant design.
- **gorilla/websocket**: rejected — nhooyr.io/websocket has a cleaner context-aware API and is the actively maintained successor; both are pure Go.

## Verification

- `go test ./internal/changefeed/... ./internal/realtime/...` — unit tests on both backends.
- `make conformance SUITE=change_feed` — P5-001 dual-backend conformance.
- `make conformance SUITE=realtime_recovery` — P5-003 dual-backend conformance.
- `make conformance SUITE=replay_compaction` — P5-004 dual-backend conformance.
- `make security SUITE=websocket_authorization` — P5-002/P5-006 dual-backend security.
- `make phase-gate PHASE=5` — Phase 5 exit gate.
