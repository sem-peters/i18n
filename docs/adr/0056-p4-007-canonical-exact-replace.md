# ADR 0056: P4-007 canonical exact replace (preview issuance, R-A atomic apply, exact_replace suite)

- **Status:** Decided (P4-007 implementing agent, 2026-12-24; second session after mid-task context compaction — decisions D-01..D-15 kept, proving-test defects and two contract-classification gaps fixed forward as D-16..D-21, summarized inline below).
- **Date:** 2026-12-24
- **Task:** P4-007 (REQ API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007, RT-003)
- **Requirements:** API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007, RT-003
- **Depends on:** P3-006 (exact-replace contract + golden fixtures, ADR-0045), P4-003 (preview receipts + shared idempotency, ADR-0053), P4-006 (atomic copy / R-A apply pattern, ADR-0055) — all complete. Contract authority: ADR-0016 (receipts), ADR-0011 (idempotency/retention), ADR-0045 + `docs/contract/fixtures/exact-replace/` (the golden apply/rollback/retry matrix), `docs/contract/error-codes-v1.json`, `api/openapi/v1/openapi.json` (`x-api008-replay-contract`).

## Context

P4-007 completes the canonical exact replace: the registered `exact-replace:preview` /
`exact-replace:apply` operationIds (`api/openapi/v1/openapi.json`) are mounted, the complete
canonical desired-state snapshot previews against the current target under one snapshot identity
and applies atomically so the target exactly equals the desired state — omitted keys delete,
omitted namespaces/locales are validation errors, all-null keys remain present, namespaces and
languages are never created or deleted — with the API-008 idempotency primitive wrapping both
flows and exactly one durable `environment-replaced` event per apply. The P3-006 golden
apply/rollback/retry matrix (`docs/contract/fixtures/exact-replace/apply-contract-cases-v1.json`,
16 cases + the sequential replay case) is made REAL by the `exact_replace` suite on both
backends. The P4-006 review-round rulings (R-A three-phase apply, G-2 in-tx abort-without-
recording, overload controls, G-3 openapi parameter parity, G-4/G-5 proving tests, lesson-9 hash
fidelity, hygiene) are implemented from the start.

## Decisions

### 1. Flows, authorization, and the R-A three-phase structure (D-01, D-13)

- **Preview** authorizes target `content.read` + `content.write` at whole-environment scope (the
  brief's deliverable-1 wording) as two engine decisions before phase A; the HTTP edge gate
  authorizes only the caller-named target read (anti-enumeration ordering, ADR-0054 pattern).
- **Apply** authorizes the full AUTH-003 exact-replace row — `authz.ActionExactReplace`
  (target read + target write + `environment.exact-replace`) — as ONE compound decision BEFORE
  the idempotency primitive, and revalidates it IN-TX through the tx-bound cache-less engine
  (`Config.EngineOn`); a denial ABORTS WITHOUT RECORDING (ruling G-2: `idempotency.AbortWithoutRecord`
  + DeleteRunning — fresh 403, zero writes, no durable record, same-key retry re-executes).
- **Apply body = the same complete desired-state payload as the preview** (registered openapi:
  "Apply uses this same body plus X-I18N-Receipt"); the declared
  `expectedContentRevision`/`expectedStructureRevision` inside the body are verified against the
  plan vectors in phase C, and the desired-payload/change-set hashes are binding fields verified
  by receipt consumption — "apply presents a different body than previewed" fails closed by
  construction.
- **R-A three phases** (ADR-0055 §16 reused): phase A — ONE short read-only tx reading the
  review-basis metadata (structure revision, target content revision, and the application's
  ordered locale + namespace sets — indexed reads, R-Q cheap-first) with EARLY classification of
  a stale declared basis and of DFF-007 completeness; phase B — ONE read-only snapshot tx
  (target content read set + set-based per-namespace revisions) commits BEFORE the O(K×L) diff /
  change-set-hash / mirror-classification compute, which runs OUTSIDE any transaction (the SQLite
  `_txlock=immediate` rule); phase C — ONE short `DoTx`: revision-row lock FIRST (the domain
  mutator convention — verified to still hold for both exact-replace flows), in-tx authorization
  revalidation, in-tx completeness re-verification, set-based re-read of EVERY bound counter
  (O(namespaces) statements, NOT O(K×L)), declared-vs-plan vector check, receipt consumption,
  staged SET-BASED mirror writes (`domain.MirrorChangeSetFromDiff` +
  `TranslationStore.ApplyMirrorTx`), exactly ONE outbox event, the outcome — all in the same tx.
- **Overload controls on apply**: semaphore + rate bucket yes, export timeout no (O-1/D-32,
  `acquireApplyControls` pattern); cancellation semantics come from the primitive's `DoTx`.

### 2. The desired-state payload: one parser, three hash domains, bounded memory (D-02, D-04, D-05)

- **One authoritative parser** (`translations.ParseDesiredStatePayload`) for both representations
  (canonical JSON + NDJSON). The HTTP layer runs it before any authorization gate (grant-independent
  400s) and passes its results through the command; the service re-validates structure
  (`validateDesiredStateStructure`) and completeness against the live application structure. No
  double parse, no divergent parsers. Parse rejections carry registered codes directly:
  `unknown_field`, `duplicate_key`, `invalid_json`, `invalid_canonical_json`, `invalid_ndjson`,
  `validation_failed`, `desired_state_incomplete`, `payload_too_large`.
- **Three hash domains, each pinned**: (1) `desiredPayloadHash` = SHA-256 over the EXACT wire
  bytes (binds the representation: JSON `sha256:d32e8a29…` ≠ NDJSON `sha256:c69fac17…`, both
  pinned against the golden fixtures); (2) the API-008 envelope Body (JSON: payloadSha256 over the
  exact bytes; NDJSON: the ReadNDJSON payload domain + recordCount excluding the header — the
  P3-005 bulk-upsert convention); (3) `changeSetHash` = SHA-256 over the canonical
  `exact-replace-change-set` document — reproduced BYTE-EXACTLY against the golden fixture
  (`sha256:17f2393f…`) by `TestExactReplaceGoldenChangeSet`. The API-008 payload hash binds the
  body bytes PLUS the exact `X-I18N-Receipt` value (lesson-9 hash fidelity; `applyExactReplace`
  is in the primitive's body-carrying-receipt set, which requires the receipt).
- **Bounded memory**: `MaxExactReplaceBodyBytes` = 64 MiB normative ceiling enforced in the parser
  (413 `payload_too_large`) for every caller; the HTTP layer applies its configured cap (clamped,
  never raised) before reading; NDJSON is framed/validated record-at-a-time via
  `canonical.ReadNDJSON`. DFF-007 exempts exact replace from DOM-013's small-upsert limit; the
  ceiling is what keeps memory bounded per DFF-006. Suite evidence:
  `bounded_memory_large_payload` (2,000 keys × 2 locales preview + apply, plus over-ceiling 413).

### 3. Diff, change set, and completeness semantics (D-03, D-09, D-10, D-11, D-15)

- `domain.ComputeExactReplaceDiff` shares `computeDiff` with `requireDistinct=false`; both sides
  carry the target slug as label (the desired side is not an environment). Verified to reproduce
  the golden changeCounts exactly.
- The change-set document includes only CHANGED keys/cells (D-10); unchanged keys/cells are
  excluded — the receipt binds the bounded change counts separately.
- Cursor source label = the TARGET environment slug (D-09): diff cursors never carry
  source == target, so the label is collision-free; `translations.ExactReplaceDiffCommand` is
  exported so the HTTP pre-gate and the service validate the identical query identity.
- Completeness classification (D-11): omitted application namespace/locale → 400
  `desired_state_incomplete`; omitted locale in a key's values map (vs the payload's own locale
  list) → 400 `desired_state_incomplete` (parser, grant-independent); unknown/extra namespace or
  locale, wrong locale order, target mismatch → 400 `validation_failed`; duplicate identity →
  400 `duplicate_key`; unknown field → 400 `unknown_field`.
- Preview details render through the shared `diffDetailsWire` with sourceValue = the DESIRED cell,
  targetValue = the CURRENT cell, sourceValueRevision = null (a payload side has no stored
  revision — truthful) (D-15).

### 4. Apply-time rejection classification follows the registered golden matrix (D-20, D-21 — session 2)

The registered golden apply matrix (`apply-contract-cases-v1.json`) and the Perl contract model
(`docs/contract/tests/lib/I18N/Contract/Apply.pm`) pin the exact classification, and the
registered `x-api008-replay-contract` pins which rejections are recorded vs fresh
(`recordableStatuses` includes 400/409; `freshStructuredErrorOnlyCodes` lists the parse/authz/
idempotency rejections). Implemented exactly:

- **Target CONTENT revision mismatch** (declared basis, bound target/per-namespace content
  revision, declared-vs-plan vectors) → recorded 409 **`revision_conflict`** on the wire, via the
  `exact_replace_snapshot_changed` service code (the P4-003/P4-006 snapshot-changed pattern; no
  new contract code). **STRUCTURE revision mismatch** → recorded 409 **`receipt_stale`**. Content
  takes precedence when both moved (the model checks content first;
  `revalidateExactReplaceBoundRevisions` checks content counters before the structure counter).
  This differs deliberately from the P4-006 COPY apply (all apply staleness → `receipt_stale`,
  ADR-0055): a different operation with a different registered matrix — the P3-006 exact-replace
  matrix governs exact replace. The PREVIEW keeps the repo-wide preview convention (any
  bound-counter mismatch → `exact_replace_snapshot_changed` → wire `revision_conflict`); no
  registered source pins preview codes.
- **DFF-007 completeness rejections at APPLY are RECORDED 400 outcomes** (matrix cases 1/2:
  `executionStarts=1`; 400 is recordable and `desired_state_incomplete` is not fresh-only).
  Phase A classifies completeness early against the structure sets read in the same cheap tx
  (skipping the O(K×L) phase B when incomplete); the phase-C handler re-verifies completeness
  against its own fresh in-tx structure read BEFORE the revision revalidation (the model's
  precedence: completeness before revisions) and before any write — fail-closed. A same-key retry
  replays the recorded 400. Grant-independent schema rejections (`unknown_field`, `duplicate_key`
  — fresh-only codes) still return fresh from the command validation/parser (matrix cases 3/4:
  `executionStarts=0`).
- **Recorded deviations, with rationale**: (a) the omitted-locale-in-values-map rejection stays
  parser-fresh (brief ruling 6 mandates the strict pre-primitive decode; the desired-state schema
  declares every values map must contain exactly the payload's locale set) although the Perl model
  simulates it inside the execution; (b) the preview keeps its fresh phase-B completeness rejection
  (no registered source pins preview recording); (c) a structure change between phase A and
  phase B (A/B race) still surfaces the phase-B backstop as a fresh 400 — the common and
  matrix-modeled shapes are recorded; (d) when a receipt is expired AND the state moved, the
  revision revalidation (phase C step order) classifies first — no registered case pins that
  combination.

### 5. Receipts, idempotency, event policy (D-06, D-12)

- The preview issues a `previewExactReplace`-bound receipt (NO source binding; fixed 900 s) through
  the idempotency primitive; the apply consumes an `applyExactReplace`-bound receipt whose binding
  carries target content revision, structure revision, per-namespace revisions, scope, the
  desired-payload SHA-256, and the change-set hash — rejections record WITHOUT consuming.
- API-008 wraps both flows: ULID keys, completed-record lookup BEFORE stale checks (a completed
  retry replays even after receipt expiry and state movement — matrix case 12), payload mismatch
  409 and key expiry 410 as FRESH errors checked before the record state (matrix cases 13/14;
  both codes are fresh-only), single-flight, replay with `receiptRedacted`.
- The `environment-replaced` event carries NO `sourceEnvironment`/`sourceContentRevision` and
  additionally carries `desiredPayloadHash` alongside `changeSetHash` (D-06); exactly ONE event
  per apply in the same tx; a no-op apply emits exactly one with `noop:true`, all-zero counts
  (all seven, including missingValues), and unchanged revisions on an advanced sequence
  (addendum §3). The apply response carries the post-apply revision vector so the client refreshes
  its snapshot from the response (deliverable 3).
- Test instrumentation hooks (D-12, nil in production, wired through `translations.Config`):
  `ExactReplaceApplyBeforeTxHook` (revocation window), `ExactReplaceAfterSnapshotReadHook`
  (compute-window edit — **fires on the APPLY path only**, the P4-006 precedent that
  `copyApplyAfterSnapshotReadHook` is apply-only; the shared plan compute is called by both flows,
  so an un-gated hook fired during the preview and deadlocked the barrier test — fixed in session 2
  as D-19), `ExactReplaceApplyAfterWritesHook` (mid-apply failure injection).

### 6. Suite shape, contract-suite pins, and openapi (D-07, D-08, D-14)

- ONE registered suite `exact_replace` (12 cases) in `conformance.SuiteManifest` runs under BOTH
  verification kinds — `make conformance SUITE=exact_replace` and `make security SUITE=exact_replace`
  look the suite up by name and validate the envelope's suite name against the selector (the
  diff_receipts precedent). Wrapper scripts mirror `atomic_copy.sh` with
  `GOFLAGS="-race -timeout=20m"`.
- The P3-006 contract suite's two pins asserting the pre-P4-007 UNIMPLEMENTED status were updated
  to the implemented truth (NOT deleted — lesson 12): `openapi_exact_replace_marked_implemented`
  (disclaimer removed, "Implemented in P4-007 (ADR-0056)" present) and
  `apply_routes_registered_in_production_handler` (RegisterRoutes mounts the route constants,
  matching the openapi paths). The suite stays 22 cases and passes.
- openapi.json: description-only edits (skeleton disclaimer → implemented-status text mirroring
  the P4-006 convention) plus the preview's conditionally-required inline `X-I18N-Receipt`
  parameter (G-3 parity). No schema/operationId/path changes.

## Alternatives considered

- **Mirroring the golden fixture scenario exactly (en/fr/de + web/empty) in the conformance
  suite**: rejected — the suite runs the repo-standard P2 structure (en+de, app+admin) shared by
  every P4 suite; the registered golden counts and the byte-exact change-set hash are already
  pinned against the fixture files by `internal/translations.TestExactReplaceGoldenChangeSet`, and
  the conformance case asserts its own scenario's independently-derived counts (D-16). The
  scenario shape (creations/modifications/deletions, missing/empty/all-null, omitted-key deletion)
  is preserved one-to-one.
- **Classifying all apply staleness as `receipt_stale` (the P4-006 copy pattern)**: rejected —
  the registered exact-replace golden matrix and the Perl contract model explicitly classify
  content → `revision_conflict`, structure → `receipt_stale` (D-20).
- **Leaving apply completeness rejections fresh (pre-primitive)**: rejected — the replay contract
  makes 400 recordable and `desired_state_incomplete` is not fresh-only, and the matrix expects
  `executionStarts=1` (D-21).
- **A separate apply declaration document (copy-apply style)**: rejected — the registered openapi
  specifies the same body plus the receipt header (D-13).

## Consequences

- Both exact-replace routes are mounted in the production handler and wired in the composition
  root; HTTP error mappers cover every new code; no new tables were needed.
- The P3-006 contract suite's two pins now assert the implemented truth (D-07); the suite remains
  22 cases and passes on both backends.
- Residuals / accepted deviations are recorded in §4 (parser-fresh omitted-locale, preview-fresh
  completeness, the A/B-race fresh edge, the expired-and-moved ordering) — each with its registered
  source or absence-of-source rationale.
- Evidence: `make conformance SUITE=exact_replace` and `make security SUITE=exact_replace` — 12
  cases × SQLite/PostgreSQL under `-race`, all passing (golden apply/rollback/retry matrix made
  real incl. the recorded-400 completeness semantics and the content/structure staleness
  classification, no-op event shape, failure injection, bounded memory, concurrent-edit
  invalidation, authorization/receipt/idempotency attacks with zero row deltas, HTTP wire
  contract), plus dual-backend `internal/translations` golden tests (payload hashes, byte-exact
  change-set hash, invalid fixtures, completeness, parser ceiling) and the full regression
  battery (atomic_copy, copy_outbox_integration, copy_planning, diff_receipts, diff_taxonomy,
  diff_presentations, outbox_primitive, write_idempotency, bulk_upsert, exact_replace_contract,
  security diff_receipts) and `make traceability-check`.
