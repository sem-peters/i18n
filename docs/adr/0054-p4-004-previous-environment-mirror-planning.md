# ADR 0054: P4-004 previous-environment mirror planning (immediate-predecessor enforcement, full-mirror plan artifact, one-snapshot binding inputs)

- **Status:** Decided (P4-004 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Task:** P4-004 (REQ DFF-003, DOM-006)
- **Requirements:** DFF-003, DOM-006
- **Depends on:** P4-003 (preview receipts and shared idempotency, ADR-0053) — complete at HEAD `53c3f8c`; P4-001 (directional diff computation, ADR-0051) — complete; P4-002 (diff presentation, ADR-0052) — complete; P1-009 (environment linear order and predecessor resolution) — complete. Contract authority: ADR-0016 (copy receipts bind immediate-predecessor source/target revisions and never a desired-payload hash), ADR-0011 (idempotency/retention), ADR-0019 (controlling handoff), ADR-0002 (module boundaries).

## Context

DFF-003 ("Previous-environment full mirror") requires that copy permits ONLY the immediate predecessor as source and mirrors the entire target: after apply, target keys and language values exactly match the source across all namespaces, including creations, modifications, deletions, and missing values, always behind the full diff review workflow. DOM-006 defines "previous environment" as the immediate predecessor AT EXECUTION TIME in the application's reorderable linear environment sequence. P4-004 delivers the PLANNING half of that requirement: the reviewed plan artifact a copy preview presents and a P4-003 copy receipt binds. Apply, receipt consumption, authorization revalidation at apply time, staged set-based writes, the transactional outbox commit, the API-008 idempotency wrapping, and the HTTP routes are all P4-006 scope; the `copy-previous:preview` / `copy-previous:apply` operationIds are registered in `api/openapi/v1/openapi.json` but deliberately unmounted until then.

Three existing primitives constrain the design and are reused rather than reimplemented: (1) the P1-009 canonical predecessor resolver (`domain.EnvironmentStore.EnvironmentOrder` + `EnvironmentLinearOrder.Predecessor` — the same read `EnvironmentStore.Predecessor` performs); (2) the P4-001 directional diff (`readDiffSnapshotOn` + `computeDiffFromSnapshot` + `computeChangeSetHash`), whose source → target direction already describes exactly the operations that make the TARGET match the SOURCE; (3) the P4-003 receipt binding convention (`receiptBindingFromDiff` / `revalidateBoundRevisions` in `internal/translations/receipts.go`), which reads the TARGET environment's per-namespace content revisions into the binding's single namespace-revision map.

## Decisions

### 1. Planning-only scope boundary

`Service.PlanPreviousCopy` (`internal/translations/copy_plan.go`) computes and returns the plan artifact and nothing else. It performs no content write, emits no outbox event, opens no idempotency scope, issues no receipt, and defines no HTTP route. Rationale: the plan is a read-only preview primitive; wrapping it in API-008 and mounting routes before the apply semantics exist would invite a preview flow that mints capabilities nothing can consume. The capability needs no new store methods, no migration, no new error codes, and no OpenAPI change; it composes the existing service's read phases, so no composition-root wiring changes either (the method lives on the already-wired `translations.Service`).

### 2. The command carries a PROPOSED source that must equal the in-snapshot resolved predecessor

`CopyPlanCommand` names the application, the target environment, and a proposed source environment. The proposed source is REQUIRED (an empty slug fails grant-independent slug validation, 400) and must equal the target's immediate predecessor in the application's CURRENT linear order, resolved inside the planning snapshot. Any mismatch is rejected — including first-environment targets (no predecessor exists, so no source can ever be permitted) and sources that are not environments of the application at all (cross-application slugs). Rationale: DFF-003's "copy permits only the immediate predecessor as source" is enforced at the planning primitive itself, so no caller — HTTP handler, CLI, or test — can plan a mirror from an arbitrary environment, even though the registered `CopyPreviewRequest` contract exposes no client source selector at all. **P4-006 integration note:** the future HTTP handler resolves the predecessor in a pre-read (it needs the resolved source for authorization anyway) and passes it as the proposed source; the planner re-verifies it inside its one snapshot and fails closed (400) under a concurrent reorder, so a torn plan is impossible.

### 3. Predecessor resolution joins the ONE snapshot transaction

The environment linear order is read THROUGH the same read-only repeatable-read transaction as every content read and every bound revision (`domain.NewEnvironmentStore(tx, …).EnvironmentOrder`), before the shared `readDiffSnapshotOn` phase and the target per-namespace revision read — eleven statements total, independent of the namespace count. Rationale: the one-snapshot read rule (every input bound into a decision is read inside ONE transaction, ADR-0053 §Decision 3) extends to the predecessor relationship itself — reading the order in a separate transaction would let a concurrent reorder tear the plan from its content snapshot (plan computed for predecessor P over a state where P is no longer the predecessor). The pure diff computation and change-set hash run AFTER the commit, so no lock is held during the O(K×L) comparison (the R-A pattern recorded in ADR-0053).

### 4. Error classification

All classifications are grant-independent and never name an environment the caller did not name (anti-enumeration): a rejection never echoes the actual predecessor's identity. Existence classifications (404) precede rule classifications (400), matching the diff's unknown-slug handling.

| Condition | Status | Service code | Wire code (P4-006 mapping, via existing `mapServiceCode`) |
| --- | --- | --- | --- |
| Malformed slug, empty proposed source, source == target | 400 | `invalid_argument` | 400 `validation_failed` |
| Target is the first environment (no predecessor exists) | 400 | `invalid_argument` | 400 `validation_failed` |
| Proposed source exists but is not the immediate predecessor | 400 | `invalid_argument` | 400 `validation_failed` |
| Target or proposed source not in the application's order (unknown or cross-application slug) | 404 | `environment_not_found` | 404 `resource_not_found` |
| Unknown application | 404 | `application_not_found` | 404 `resource_not_found` |
| Missing content.read on either side | 403 | `permission_denied` | 403 `permission_denied` |

Rationale for 400 (not 409) on the predecessor rejections: the request itself is impermissible under DFF-003 — retrying the same request never succeeds without changing the request (a reorder changes which request is valid, and the client must re-review anyway), so this is a semantic validation failure, not a retryable state conflict. Rationale for 404 on unknown/cross-application slugs: environment slugs are application-scoped, and the P4-001 diff already classifies a slug existing only in another application as 404 after authorization (ADR-0051 §5); the planning capability matches that classification exactly. No new contract code is added; every service code already maps through the existing `mapServiceCode` table.

### 5. The plan artifact shape and the receipt binding convention

`CopyPlan` carries: the ordered pair identity (application, resolved source, target), the shared structure dimensions (ordered locales, ASCII-sorted namespaces), the complete change set (`domain.DiffResult` — every value-level delta with both sides' exact states plus the full-state key summaries), the bounded change counts (`receipts.ChangeCounts`, truthful by construction from the result), the deterministic change-set hash, both sides' revision vectors, the application structure revision, and the TARGET environment's per-namespace content revisions whose keys equal the scope namespace set exactly (empty map iff the scope is empty — zero-namespace applications are valid per DOM-003 and `Binding.Validate`).

`CopyPlan.ReceiptBinding()` builds the `receipts.Binding` a P4-003 copy-preview issuance binds: operation `applyPreviousCopy` (the APPLY operation the preview authorizes — exact operation binding, ADR-0053), the pair identity, the complete namespace/locale scope, both content revisions, the target per-namespace revisions, the structure revision, the change-set hash, and the bounded counts — and never a desired-payload hash (ADR-0016: copy receipts bind immediate-predecessor source/target revisions and never contain `desiredPayloadHash`). The namespace-revision map follows the P4-003 convention (the TARGET's revisions — what `receiptBindingFromDiff` receives and `revalidateBoundRevisions` revalidates); source-side changes are bound through the source content revision, which `advanceContentRevisionsTx` advances on every source content write together with the per-namespace revision. The conformance suite pins that every produced binding satisfies `receipts.Binding.Validate`, including the empty-scope case.

### 6. Authorization is fail-closed on both sides and runs before any read

`PlanPreviousCopy` requires `content.read` at WHOLE-ENVIRONMENT scope on BOTH the target and the proposed source, exactly like `DiffEnvironments` (AUTH-003/AUTH-009): the plan reveals both environments' full content, so a caller holding read on only one side — or namespace-scoped grants on every namespace, or write-only — is denied 403; the read is never silently narrowed to the granted side. Authorization runs BEFORE the snapshot transaction opens: the engine reads through the pool, never inside the snapshot transaction (the SQLite `MaxOpenConns(1)` self-deadlock rule recorded in ADR-0053). Processing order matches the diff exactly (validate → resolve → authorize → one snapshot → post-commit compute), so the error contract is grant-independent.

### 7. Determinism and the full-mirror direction

The plan computes the P4-001 diff in the source → target direction with NO namespace filter — the full mirror spans ALL namespaces and ALL application locales, per DFF-003. The change-set hash is `computeChangeSetHash` itself (canonical RFC 8785 encoding of sorted lists), so identical database states produce byte-identical plans on both backends. The conformance suite pins the plan's hash for the shared golden matrix (application `acme`, dev → prod) to the P4-001 golden constant `sha256:4fac83b92077ff8093a9adb980139e6f8b7f60c128af7a514ae8f0b96eb1b8e9`, which P4-001 cross-verified with an independent Python SHA-256 computation over hand-transcribed canonical document bytes — the plan must reproduce it because it reuses the same computation over the same ordered pair, and both backends must produce it because the encoding is canonical.

## Consequences

- **P4-006 consumers:** issue copy-preview receipts from `plan.ReceiptBinding()` (binding `applyPreviousCopy`); hash the apply envelope with `HashBodyEnvelopeWithReceipt` over the canonical copy-apply body (ADR-0053 R-M/R-S — never the no-body helper); revalidate authorization, the immediate predecessor, the receipt, and every bound revision inside the apply transaction. A reorder between preview and apply invalidates the receipt through the bound structure revision (DOM-011).
- **No new attack surface:** no route, no token, no write, no new error code, no migration, no OpenAPI change. The predecessor rejections never disclose the actual predecessor's identity.
- **Statement count:** the planning snapshot performs eleven statements independent of the namespace count (order read, application revisions, two content revisions, locales, namespaces, four set-based content reads, one set-based namespace-revision read).
- **Traceability:** the `- **Requirements:**` line carries bare IDs only; no pinned plan/spec/addendum/validator file was touched, so the `make traceability-check` evidence block remains valid.
- **Known limitation (recorded, owned by P4-006):** the proposed-source parameter means the future HTTP handler must pre-resolve the predecessor for authorization; the planner's in-snapshot re-verification makes that fail-closed, but a coordinator-preferred delegate mode (empty proposed source meaning "resolve it yourself") was deliberately NOT added in this task to keep the brief's enforcement matrix exact.

## Evidence

Verification battery (2026-12-23, both backends — SQLite embedded and PostgreSQL via `I18N_CONFORMANCE_POSTGRES_DSN`), verbatim summaries:

- `go build ./...` — exit 0. `go vet ./...` — exit 0, clean.
- `go test ./internal/translations/ -run 'TestPlanPreviousCopy' -race -p 1 -count=1 -v` — all six new unit tests PASS on both `sqlite` and `postgres` legs (predecessor enforcement matrix, full-mirror equality, empty-source edge cases, binding inputs, authorization, determinism).
- `make conformance SUITE=copy_planning` — exit 0, `"status":"passed"`; both `sqlite` and `postgres` legs passed all 9 cases (`predecessor_enforcement_matrix`, `full_mirror_plan_equality`, `plan_applies_to_scratch_target`, `missing_value_propagation`, `deletion_propagation`, `empty_source_edge_cases`, `plan_binding_inputs_valid`, `change_set_hash_deterministic`, `authorization_fail_closed`); the golden change-set hash `sha256:4fac83b92077ff8093a9adb980139e6f8b7f60c128af7a514ae8f0b96eb1b8e9` reproduced on both legs.
- No regressions: `make conformance SUITE=diff_taxonomy`, `SUITE=diff_presentations`, `SUITE=diff_receipts`, `SUITE=outbox_primitive` — all exit 0, `"status":"passed"`, both backends each.
- `go test ./internal/... -p 1 -count=1` — exit 0, all 26 packages pass (zero failures). `go test ./internal/translations/... ./internal/receipts/... ./internal/domain/... -race -p 1 -count=1` — exit 0. `go test ./conformance/... ./cmd/... -p 1 -count=1` — exit 0, all packages pass.
- `make traceability-check` — exit 0, `"status":"passed"`.
