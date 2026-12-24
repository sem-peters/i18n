# ADR 0056: P4-007 canonical exact replace (preview issuance, R-A atomic apply, exact_replace suite)

- **Status:** Decided (P4-007 implementing agent, 2026-12-24; second session after mid-task context compaction — decisions D-01..D-15 kept, proving-test defects and two contract-classification gaps fixed forward as D-16..D-21; fix round after coordinator review — rulings B-1, M-1..M-8 + minors implemented as D-23..D-41; coordinator follow-up — the M-8b known-rollback window analysis and fix implemented as D-42; second follow-up — preview-flow classification accepted as a recorded deviation (D-43, Consequences record-only entry), summarized inline below).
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
fidelity, hygiene) are implemented from the start. The coordinator's P4-007 fix-round rulings
(B-1 exact locale-set validation, M-1 ruled request ordering + dedicated body bound + memory
instrumentation, M-2 O(V) validate-once, M-3 single-pass parse+hash, M-4 statement-count pin,
M-5 REST snapshot refresh, M-6 continuation matrix, M-7 route-family isolation + in-tx denial
headers, M-8 attack-matrix completeness, minors) are implemented in the fix round — D-23..D-41; the coordinator follow-up (M-8b known-rollback storage-failure window fix on both apply flows, copy-previous openapi continuation wording) is D-42.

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
  `_txlock=immediate` rule); phase C (APPLY only) — ONE short `DoTx`: revision-row lock FIRST
  (the domain mutator convention), in-tx authorization revalidation, in-tx completeness
  re-verification, set-based re-read of EVERY bound counter (O(namespaces) statements, NOT
  O(K×L)), declared-vs-plan vector check, receipt consumption, staged SET-BASED mirror writes
  (`domain.MirrorChangeSetFromDiff` + `TranslationStore.ApplyMirrorTx`), exactly ONE outbox
  event, the outcome — all in the same tx. **Lock-first scope correction (fix round, D-41)**:
  the revision-row lock FIRST holds for the APPLY phase C only; the PREVIEW's issuance and
  stale-basis `DoTx` open with revalidation reads (bound-revision revalidation, then the
  declared-basis re-verify, then the receipt insert) and take NO revision-row lock — the P4-003
  preview precedent: a preview issues a capability and mutates no content, so the mutator
  convention does not apply. The earlier "verified to still hold for both exact-replace flows"
  wording was an overclaim, corrected here.
- **Overload controls on apply**: semaphore + rate bucket yes, export timeout no (P4-006
  O-1/D-32, `acquireApplyControls` pattern); cancellation semantics come from the primitive's
  `DoTx`.
- **Ruled request ordering, BOTH routes (M-1, fix round, D-24)**: (1) authn + path-scoped
  authorization FIRST (the application+environment slugs are in the path; authorization runs
  BEFORE the body is read — the R-N cheap O(1) validations — slug shape, query-param absence,
  media type — stay ahead of it, grant-independent); (2) overload controls (operation semaphore
  + rate bucket) BEFORE the body read; (3) body read with the 64 MiB ceiling enforced DURING
  the read (`io.LimitReader` over an `io.TeeReader` into the SHA-256 hasher — never buffer
  beyond the ceiling; over-ceiling → 413 `payload_too_large`); (4) SINGLE-PASS parse +
  validate + hash (§2); (5) idempotency lookup; (6) plan/diff (R-A phase B, outside any lock).
  A DEDICATED small concurrency bound covers the body-buffering work:
  `defaultExactReplaceBodyConcurrency = 4` slots (`WithExactReplaceBodyConcurrencyLimit`
  option, semaphore-pointer form matching `WithExportConcurrencyLimit`; nil disables), installed
  by `NewHandler` — NOT the 64-slot export semaphore for buffering. The slot covers the read +
  parse and is RELEASED before the service call, so the bounded term is one staged payload per
  slot. cmd/server does not pass the option: production runs the `NewHandler` default of 4.
  The handler re-derives the request context with the resolved application
  (`translations.WithResolvedApplication`) so the resolved-application cancellation semantics
  survive the reordering. Pinned by `TestExactReplaceRouteOrderingM1` — exactly what is
  pinned where (round-2 D-44 corrected the earlier "both routes" overclaim): 401
  `authentication_required` and 403 `permission_denied` before any body read on BOTH routes
  (legs 1a/1b preview, 1c/1d apply), the parse-400 control with valid credentials (preview),
  the dedicated-semaphore drain → 503 `overloaded` with zero records and release → same-key
  200 on BOTH routes (legs 3/3b), the configured body cap → 413 `payload_too_large` during
  the read on BOTH routes (leg 4 + apply mirror), and the per-key completeness Details on the
  wire (leg 5, preview; the payload-level omission Details on both routes + replay are pinned
  by the conformance case `recorded_completeness_details_wire_pin`, D-44). The apply route's
  authz-before-body precedence is thereby pinned by an executing test, not code reading.
- **Stale∧incomplete precedence divergence (fix round, D-41)**: when the declared basis is
  stale AND the payload is incomplete, APPLY returns the recorded 400
  `desired_state_incomplete` — completeness wins: the phase-C handler re-verifies completeness
  against its own fresh in-tx structure read BEFORE the revision revalidation (the registered
  Perl contract model's precedence) — while PREVIEW returns the recorded 409
  `exact_replace_snapshot_changed` — staleness wins: the preview's R-Q phase A classifies the
  stale basis before paying the O(K×L) plan compute that carries the completeness check, so the
  stale-basis handler re-verifies only the revisions. No registered source pins the preview
  combination; the apply side follows the registered golden matrix + contract model. Deliberate,
  documented divergence.
- **Monotonic-edge in-tx compute residual (fix round, perf minor, D-41)**: on the rare
  stale-basis monotonic edge (the declaration named a future revision that has since arrived),
  `computeExactReplacePlanOn` runs the FULL O(K×L) plan compute INSIDE the write transaction on
  both flows (apply phase C and preview stale-basis/issuance) — deliberately triggerable for
  exact replace because the client declares the expected revisions. Documented like P4-006's
  copy residual: the edge is rare, fails closed (the binding revalidation still rejects when
  the state moved), and the common path never computes in-tx.

### 2. The desired-state payload: one parser, three hash domains, bounded memory (D-02, D-04, D-05)

- **One authoritative parser** (`translations.ParseDesiredStatePayload`) for both representations
  (canonical JSON + NDJSON), run by the HTTP layer UNDER the M-1 ruled ordering (§1) — after
  authn + path-scoped authorization and the overload controls, never before them — passing its
  results through the command; the service re-validates only what the transaction requires
  (`validateDesiredStateStructure` cheap shape checks + completeness against the live application
  structure; the per-key locale scan is NOT repeated — M-2/D-25). **Single-pass reality (M-3,
  fix round, D-26)**: the parser makes ONE pass over the wire bytes — NDJSON is framed and
  validated record-at-a-time via `canonical.ReadNDJSON` while the exact wire bytes tee into the
  SHA-256 hasher once; the discarded first-pass `NDJSONHashes` is deleted. Round-2 D-44 wording
  correction (the earlier "no re-encoding pass and no second tree" was an absolute overclaim):
  what was eliminated is the SEPARATE pass and the post-parse retention — on the JSON path
  `canonical.Validate` still builds the generic tree and transiently emits the canonical
  re-encoding inside the single pass, coexisting with the accumulating `DesiredState` during
  the parse window; that transient coexistence is bounded by the 4-slot body semaphore and
  covered by the proven 6× memory multiple (§memory). The wire hash binds the payload: JSON
  uses the wire hash as the desired-payload hash; NDJSON cross-checks the wire hash against the
  canonical representation hash and fails closed with 500 on mismatch. Record-only (D-44): the
  JSON path has no NDJSON-style cross-check — safe today by construction, because the
  registered JSON desired-payload algorithm IS the sha256 over the exact wire bytes (the wire
  hash is used as-is, so there is no second domain to disagree with); the NDJSON cross-check
  exists because its two hash domains (wire vs canonical representation) are distinct.
  Parse rejections carry registered codes: `unknown_field`, `duplicate_key`, `invalid_json`,
  `invalid_canonical_json`, `invalid_ndjson`, `validation_failed`, `desired_state_incomplete`,
  `payload_too_large` (413 — enforced by the handler's ceiling-during-read and the parser's
  normative ceiling), `translation_value_too_large` (413 — a per-value DOM-013 bound violation
  inside `parseDesiredStateValues`; the service code maps to the registered wire code
  `value_too_large` via `mapServiceCode`, so it is mapped rather than carried directly), and
  `unsupported_media_type` (415 — the handler's media-type gate ahead of authn, not the parser).
  Round-2 D-44 completed this list (it previously omitted the two 413/415 codes). With the
  sort-violation split aligned across representations (D-37): a DUPLICATE field/namespace/key
  → `duplicate_key`; an ORDERING violation (unsorted keys/records) → `invalid_canonical_json`
  (JSON) / `invalid_ndjson` (NDJSON).
- **Three hash domains, each pinned**: (1) `desiredPayloadHash` = SHA-256 over the EXACT wire
  bytes (binds the representation: JSON `sha256:d32e8a29…` ≠ NDJSON `sha256:c69fac17…`, both
  pinned against the golden fixtures); (2) the API-008 envelope Body (JSON: payloadSha256 over the
  exact bytes; NDJSON: the ReadNDJSON payload domain + recordCount excluding the header — the
  P3-005 bulk-upsert convention); (3) `changeSetHash` = SHA-256 over the canonical
  `exact-replace-change-set` document — reproduced BYTE-EXACTLY against the golden fixture
  (`sha256:17f2393f…`) by `TestExactReplaceGoldenChangeSet`. The API-008 payload hash binds the
  body bytes PLUS the exact `X-I18N-Receipt` value (lesson-9 hash fidelity; `applyExactReplace`
  is in the primitive's body-carrying-receipt set, which requires the receipt).
- **Bounded memory — truthful claim (M-1/M-3, fix round, D-40)**: `MaxExactReplaceBodyBytes` =
  64 MiB normative ceiling enforced in the parser (413 `payload_too_large`) for every caller; the
  HTTP layer applies its configured cap (clamped, never raised) with the ceiling enforced DURING
  the read. "Bounded" means bounded by payload size × a small PROVEN constant, not a flat budget:
  the residual memory term is the staged desired-state representation itself (DFF-007 requires
  whole-environment comparison), retained once per in-flight request under the dedicated 4-slot
  body semaphore (§1). The memory-instrumentation test (`TestExactReplaceParseMemoryBounded`,
  32 MiB payload, `runtime.ReadMemStats` HeapAlloc delta) defines the bound as **6× the payload
  size** and measures **4.24×** — record-only caveats (round-2 D-44, perf re-review): the
  measurement is a two-sample HeapAlloc delta, not peak sampling (a mid-window GC can understate
  peak — the error direction favors passing; mitigated by the runtime.GC() before the baseline);
  only the JSON path is instrumented (the NDJSON path's retained memory is unmeasured); and the
  6× bound vs 4.24× measured leaves ~1.4× headroom — it catches a second full tree (~+2-3×) but
  would not catch re-adding a ~1× transient (e.g., a retained re-encoding buffer). The delta is
  the staged representation, because the raw wire
  buffer is built before the measurement window and released after parse. DFF-007 exempts exact
  replace from DOM-013's small-upsert limit. Suite evidence: `bounded_memory_large_payload`
  (2,000 keys × 2 locales preview + apply, plus over-ceiling 413 and near-ceiling accepted).
  **P4-010 deferral (fix round, D-41)**: the DFF-006/DFF-007 200k-value certification (temp <1 GiB,
  PERF-004 memory) is deferred to P4-010, which measures the 200k-scale budgets; this task proves
  the small-constant multiple at 32 MiB.
- **Validate-once scoping (M-2, fix round, D-25)** — what is re-validated where, and why: the
  per-key locale-set scan (`checkDesiredStateKeyValues`, O(V) per key via the prebuilt hash set)
  runs ONCE, in the strict parser, under the M-1 ordering (after authn+authz, so the CPU is never
  paid pre-auth); the service does NOT repeat it. The service re-validates only what the
  transaction requires: `validateDesiredStateStructure` (cheap shape checks — closed schemas,
  identity uniqueness) at command validation, and `validateDesiredStateCompleteness` against the
  LIVE application structure sets — phase A (cheap metadata tx, early classification) and again
  in-tx at apply phase C (the structure may have changed between phase A and the write tx;
  DFF-007 mandates the in-tx re-verification before any write). The plan construction
  (`desiredSideRows`) keeps a fail-closed backstop that rejects any unexpected locale rather than
  silently dropping it (B-1 defense in depth). Near-linear behavior is pinned by four legs
  (round-2 D-44 corrected the earlier overclaim — the first fix-round narrative claimed the
  equal-cardinality matrix discriminated the literal pre-fix loop, which its cardinality gate
  never runs on that matrix): `TestExactReplaceParseNearLinear` (equal-cardinality 840k-cell
  payload under a 20 s ceiling, measured ~3.7 s — proves the shipped parse is near-linear
  overall and catches an UNGATED quadratic re-introduction, measured ~55 s with the nested
  loop temporarily restored without the gate; it does NOT discriminate the literal pre-fix
  gated loop, which skips its loop on this matrix — verified by mutation, it passes at
  ~3.7 s); `TestExactReplaceParseMismatchedCardinalityRejects` (payload-level gate-TRUE path:
  all 12,000 locales + 1 extra → 400 `validation_failed` with `unknown_locale` details naming
  the extra, measured ~0.1 s under the 20 s ceiling); `TestExactReplaceCheckKeyValues-
  UnknownFirstMismatched` (unit-level both-wrong mismatched map — deterministic code
  discriminator: shipped unknown-first answers `validation_failed`/`unknown_locale`, the
  literal pre-fix gated loop answers `desired_state_incomplete` — mutation-verified); and
  `TestExactReplaceCheckKeyValuesMismatchedNearLinear` (unit-level 200,000 locales + 1 extra,
  2 s ceiling — shipped measures ~9 ms; the literal pre-fix gated loop restored for the
  mutation check measured ~30 s and FAILS the ceiling — mutation-verified). The literal
  pre-fix function's acceptance defect is independently caught by the B-1 parse pins.

### 3. Diff, change set, and completeness semantics (D-03, D-09, D-10, D-11, D-15)

- `domain.ComputeExactReplaceDiff` shares `computeDiff` with `requireDistinct=false`; both sides
  carry the target slug as label (the desired side is not an environment). Verified to reproduce
  the golden changeCounts exactly.
- The change-set document includes only CHANGED keys/cells (D-10); unchanged keys/cells are
  excluded — the receipt binds the bounded change counts separately.
- Cursor source label = the TARGET environment slug (D-09): diff cursors never carry
  source == target, so the label is collision-free; `translations.ExactReplaceDiffCommand` is
  exported so the HTTP pre-gate and the service validate the identical query identity.
- Completeness classification (D-11, revised by B-1/D-23 in the fix round): omitted application
  namespace/locale → 400 `desired_state_incomplete`; omitted locale in a key's values map → 400
  `desired_state_incomplete`; unknown/extra namespace or locale, wrong locale order, target
  mismatch → 400 `validation_failed`; duplicate identity → 400 `duplicate_key`; unknown field →
  400 `unknown_field`. **B-1 data-loss fix**: every included key's values map must contain
  EXACTLY the application locale SET — compared as a set against a hash set built once per
  request (O(V) per key, M-2): an unknown locale present → 400 `validation_failed` (the
  registered code chosen for "the payload names a locale the application does not have";
  unknown-locale is checked FIRST so a both-wrong map deterministically reports the unknown
  locale), an application locale missing → 400 `desired_state_incomplete`, the exact set →
  accepted (null/empty-string/string all valid per DFF-007). The equal-cardinality-different-set
  swap (values {en,fr} against app locales [en,de]) that previously passed validation and
  silently DELETED target values now rejects before any write — pinned by
  `locale_set_exact_match_data_loss_pin` on both representations and both backends, with the
  target values asserted UNCHANGED after a smuggled service-direct apply attempt (the
  `desiredSideRows` fail-closed backstop rejects any unexpected locale rather than silently
  dropping it). Completeness rejections carry error `Details {field, reason, message}` — the
  offending key/locale is the CLIENT's own payload, so it leaks nothing about server state;
  authz/existence paths keep the generic anti-enumeration pattern (D-36). Round-2 D-44 refined
  where the details appear (the fix-round wording stated this unconditionally while the apply
  route's RECORDED path dropped them — ux re-review finding 1): fresh rejections (parser and
  preview) render them at the error envelope's top level; RECORDED apply rejections carry them
  inside the bounded recorded summary — rendered on the first-execution error envelope and
  inside the idempotent-replay envelope's summary, so replays identify the offense too (the
  summary schema `idempotent-replay-v1.schema.json` gained the bounded `details` property and
  the primitive's closed summary field set with it). The `reason` token
  matches the error-v1 schema (`^[a-z][a-z0-9_]{1,63}$`: `unknown_locale`, `omits_locale`,
  `omits_application_locale`, `omits_application_namespace`) and `message` is a 1-512 char human
  sentence naming the client's own payload locale/key. Pinned on both routes + replay by the
  conformance case `recorded_completeness_details_wire_pin` (D-44, mutation-checked) and
  `TestExactReplaceRouteOrderingM1` leg 5.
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
  combination; (e) **failure-injection window analysis and classification (M-8b, fix round D-32,
  coordinator follow-up D-42)**: the mid-apply injection fires INSIDE the DoTx handler, so the
  error returns from the `contract.WithTx` callback — a **KNOWN-rollback window** ("Callback,
  begin, and before-commit failures roll back", `internal/storage/contract/tx.go`; commit errors
  are classified separately by the primitive as `CommitOutcomeUnknown`/`PostCommitError`). The
  first fix round recorded this as a divergence (the primitive's catch-all branch marked
  `recovery_required` for every non-cancellation handler error, poisoning the key); the
  coordinator's follow-up ruled that a known-rollback storage failure must map to a fresh
  retryable 503 `database_unavailable` with the key NOT poisoned, and only the ambiguous
  post-commit window maps to `recovery_required`. Implemented (D-42): both apply flows wrap
  their DoTx handler so any error carrying a storage-unavailable sentinel (the domain/receipts/
  idempotency family `mapError` checks) returns `idempotency.AbortWithoutRecord` — the primitive
  removes the durable running record (fail-closed fallback to `MarkRecoveryRequired`) and returns
  the cause fresh, the service's existing `AbortError` unwrap returns it, and `mapError`'s
  storage-sentinel branch answers 503 `database_unavailable` (retryable=true, Retry-After
  present). The primitive itself is untouched: its import graph (stdlib + canonical +
  storage/contract only) cannot see domain sentinels, so the flow declares the semantics through
  the existing G-2 mechanism. Plain non-storage handler errors keep the designed
  `recovery_required` semantics (pinned by the registered write_idempotency
  `recovery_required_no_reexecution` case and `TestDoTxRollbackThenRecovery_API008`); the
  ambiguous post-commit window keeps `recovery_required` (pinned by
  `internal/idempotency/cancellation_test.go`). Proven by the suite's failure-injection case
  (service + HTTP legs: 503 `database_unavailable` + zero writes + unconsumed receipt + SAME-KEY
  retry re-executes; mutation-checked by removing the wrap) and by
  `TestCopyApplyKnownRollbackStorageFailureMapsFresh` on the copy flow — the two apply flows
  agree. The pre-execution leg (phase-A/B storage failure before the primitive) also surfaces 503
  `database_unavailable`.

### 5. Receipts, idempotency, event policy (D-06, D-12)

- The preview issues an **`applyExactReplace`-bound** receipt (NO source binding; fixed 900 s)
  through the idempotency primitive — the P4-006 convention: a preview mints the receipt bound to
  the APPLY operation it authorizes (`receipts.go`: the receipt binds "operation it authorizes
  (applyPreviousCopy / applyExactReplace)", per ADR-0016 "An exact-replace receipt binds:
  operation applyExactReplace…"); `previewExactReplace` exists only as the API-008
  idempotency-scope operation of the preview request itself, never as a receipt binding (the
  receipts package rejects it as a binding). The earlier "`previewExactReplace`-bound receipt"
  wording was a docs error — the code was always correct; fixed in the fix round (D-41). The
  apply consumes an `applyExactReplace`-bound receipt whose binding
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
  (addendum §3). **Deliverable 3 — exactly what is proven (M-5, fix round, D-28)**: the apply
  response carries the post-apply revision vector (`result.revisionVector.contentRevision`,
  asserted equal to the REST export's `Content-Revision` header), AND an explicit authorized
  REST snapshot refresh test (`rest_snapshot_refresh_after_apply`) proves the client refresh
  path: after the apply, an authorized GET environment export with the PRE-apply ETag returns
  200 with the NEW coherent revision vector (Content-Revision +1, Structure-Revision and
  Export-Structure-Hash unchanged, ETag changed) and a body reflecting the desired state, while
  the CURRENT ETag returns 304 — the old-validator → 200-with-new-body / current-validator →
  304 ETag rules hold. The earlier "the client refreshes its snapshot from the response" wording
  overclaimed; the response-carried vector plus the explicit REST refresh test is the proven
  scope.
- Test instrumentation hooks (D-12, nil in production, wired through `translations.Config`):
  `ExactReplaceApplyBeforeTxHook` (revocation window), `ExactReplaceAfterSnapshotReadHook`
  (compute-window edit — **fires on the APPLY path only**, the P4-006 precedent that
  `copyApplyAfterSnapshotReadHook` is apply-only; the shared plan compute is called by both flows,
  so an un-gated hook fired during the preview and deadlocked the barrier test — fixed in session 2
  as D-19), `ExactReplaceApplyAfterWritesHook` (mid-apply failure injection).

### 6. Suite shape, contract-suite pins, and openapi (D-07, D-08, D-14)

- ONE registered suite `exact_replace` (17 cases after the fix round and round-2) in `conformance.SuiteManifest` runs under BOTH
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
  parameter (G-3 parity). No schema/operationId/path changes. **Fix-round addition (ux minor,
  D-41)**: the preview description now documents the continuation contract — every continuation
  page RE-UPLOADS the full desired-state payload and requires a FRESH `Idempotency-Key` per page
  (a same-key retry replays the first page's completed record, so pagination cannot reuse the
  first page's key; the M-6 matrix pins the limit/order variants hashed exactly under fresh
  keys).
- **Round-2 suite addition (D-44)**: `recorded_completeness_details_wire_pin` — the
  omits_application_locale / omits_application_namespace Details on preview (fresh), apply
  (recorded first execution) and the same-key replay envelope, both backends, mutation-checked.
- **Fix-round suite additions (D-23, D-27..D-35)**: `locale_set_exact_match_data_loss_pin` (B-1),
  `rest_snapshot_refresh_after_apply` (M-5), `preview_continuation_cursor_matrix` (M-6) and
  `receipt_route_family_isolation_reverse` (M-7a) join the registered suite; the attack cases
  gain the M-8 extensions (consumed-receipt + namespaces/languages row-count snapshots, the
  receipt-tamper and payload-level omission legs, independent-instance single-flight, the
  pre-execution authz denial); `internal/api/translationapi` gains
  `TestExactReplaceRouteOrderingM1` (M-1 ordering, dedicated-bound 503, body-cap 413, Details on
  the wire) and `TestExactReplaceApplyRouteInTxDeniedCarriesNoReplayHeaders` (M-7b);
  `internal/translations` gains the fix-round parser/plan/wire-hash/near-linear/memory/
  statement-count/sort-classification pins.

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
  completeness, the A/B-race fresh edge, the expired-and-moved ordering) — each with its
  registered source or absence-of-source rationale. The mid-apply failure-injection
  classification is no longer a deviation: D-42's window analysis showed the injection is a
  known-rollback window and fixed the mapping (§4(e)).
- Fix-round residuals recorded in §1/§2: the monotonic-edge in-tx O(K×L) compute (rare,
  fail-closed), the stale∧incomplete preview-vs-apply precedence divergence, the dedicated
  body-semaphore default of 4 not wired in cmd/server (production uses the `NewHandler`
  default), and the P4-010 deferral of the 200k-value DFF-006/007 certification.
- **Record-only — preview-flow storage-failure classification ACCEPTED as a deviation
  (coordinator ruling after D-42, decision D-43)**: the D-42 known-rollback fix
  (`wrapKnownRollbackStorageFailures`) is applied to the two APPLY flows only (exact-replace
  apply and copy apply — the data-critical flows, which agree by construction). The PREVIEW
  flows' DoTx handlers keep the primitive's catch-all classification (a storage-sentinel
  handler error still marks `recovery_required`). **Rationale (coordinator)**: the apply flows
  are the data-critical paths and are fixed; preview-flow behavior was reviewed and accepted in
  ADR-0053 (preview issuance mutates no content — it mints a capability — so a poisoned preview
  key costs a fresh preview, not a data risk). **Owner**: unifying ALL DoTx flows' known-rollback
  classification is a **P8-007 hardening candidate** (the same owner as ruling O-2's preview
  Idempotency-Key hardening). No code change to preview flows.
- Evidence: `make conformance SUITE=exact_replace` and `make security SUITE=exact_replace` — 16
  cases × SQLite/PostgreSQL under `-race`, all passing (golden apply/rollback/retry matrix made
  real incl. the recorded-400 completeness semantics and the content/structure staleness
  classification, no-op event shape, failure injection, bounded memory, concurrent-edit
  invalidation, authorization/receipt/idempotency attacks with zero row deltas, HTTP wire
  contract), plus dual-backend `internal/translations` golden tests (payload hashes, byte-exact
  change-set hash, invalid fixtures, completeness, parser ceiling) and the full regression
  battery (atomic_copy, copy_outbox_integration, copy_planning, diff_receipts, diff_taxonomy,
  diff_presentations, outbox_primitive, write_idempotency, bulk_upsert, exact_replace_contract,
  security diff_receipts) and `make traceability-check`.
