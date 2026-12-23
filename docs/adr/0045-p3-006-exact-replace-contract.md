# ADR 0045: P3-006 exact-replace contract and golden fixtures

- **Status:** Decided (P3-006 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Requirements:** API-005, API-008, AUTH-003, DFF-004, DFF-007, DOM-011. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P3-006. Depends on P2-005 (fail-closed request scopes) and P3-005 (atomic bulk upsert) — both complete. Evidence: `make security SUITE=exact_replace_contract` (22 cases) passing on SQLite and PostgreSQL, OpenAPI spectral lint, and `make test` exact-replace golden apply/rollback/retry fixture validation via `docs/contract/tests/validate-contract.pl`.

## Context

P3-006 defines the COMPLETE exact-replace CONTRACT and golden fixtures. It deliberately does NOT implement the apply endpoint — that is P4-007 scope (Phase 4), because exact replace depends on the diff-receipt primitives (P4-003) and the transactional outbox (P4-005/P4-006). The implementation plan states: "Exact replace is completed in Phase 4 because it depends on diff receipts. Phase 3 defines its complete canonical contract, authorization boundary, and golden fixtures."

Three existing artifacts constrained the design: (1) the OpenAPI document already declared both exact-replace paths (`exact-replace:preview`, `exact-replace:apply`) as "Contract skeleton only"; (2) `docs/contract/fixtures/exact-replace/` already contained the versioned golden fixtures (before/desired/after snapshots, change-set, receipt, invalid variants, and the apply-contract-cases matrix); (3) the Perl contract model (`docs/contract/tests/lib/I18N/Contract/Semantics.pm` + `Apply.pm`) already implemented `desired_errors`, `diff_exact_replace`, `after_errors`, and `evaluate_apply_case` for `make test` contract-model validation. What was missing was the executable security suite that ties these together and proves the contract is complete, consistent, and explicitly unimplemented.

## Decisions

### 1. Security suite validates the CONTRACT, not a running endpoint

`conformance/exact_replace_contract_suite.go` defines the `exact_replace_contract` suite (22 cases, registered in `SuiteManifest`, wrapped by `scripts/security/exact_replace_contract.sh`). Because apply is unimplemented, the suite validates the contract artifacts themselves rather than exercising a live HTTP endpoint:

- **Authorization boundary (AUTH-003):** runs the real P2-001 authz engine against the production migrations on both backends. Proves `ActionExactReplace` requires `content.read` + `content.write` + `environment.exact-replace` ALL at whole-environment scope on the target; namespace-scoped grants are insufficient even when held on every namespace; cross-environment and cross-application grants are denied; each of the three capabilities is independently necessary.
- **Golden fixture completeness (DFF-007, DOM-011):** loads the golden fixtures from disk and proves the desired state has every application namespace present (including empty ones), every key explicitly contains every application locale as string-or-null, the before/after states are mutually consistent with the desired state (omitted keys deleted, all-null keys present, null-vs-empty preserved), and the independently computed diff matches the golden change-set.
- **Receipt bindings (DFF-004, DFF-007):** proves the receipt binds the target content revision, application structure revision, canonical desired-payload SHA-256, and change-set hash — with NO source-environment revision — and that validity is exactly 900 seconds.
- **OpenAPI contract (API-005):** proves both operations are declared with the correct paths, operationIds, media types, schema references, and header parameters, and that both descriptions carry the "Contract skeleton only" disclaimer.
- **API-008 envelope (API-008):** proves the idempotency envelope binds the X-I18N-Receipt token into the canonical payload hash — different receipts and different bodies produce different hashes.
- **Apply explicitly unimplemented (API-005):** proves no production handler registers the exact-replace routes by scanning `internal/translations/operations.go` and `internal/api/translationapi/handler.go` for exact-replace references.
- **Apply/rollback/retry matrix (API-008, DFF-004, DFF-007):** proves the golden `apply-contract-cases-v1.json` covers all 16 required scenarios plus the sequential replay case.
- **Semantic rules (DFF-007, DOM-009, DOM-011):** proves the null-vs-empty distinction survives a canonical codec round-trip and that an all-null key remains present while an omitted key is deleted.

### 2. Suite runs on both backends even though most cases are file-based

The suite framework requires every case to run on every selected backend leg. Cases that only read fixtures from disk or exercise pure functions (OpenAPI parsing, idempotency envelope hashing, canonical codec) run identically on both legs — the backend leg provides the isolated database target that the authorization cases need, and the file-based cases simply don't touch it. This matches the existing pattern where suite cases share the leg infrastructure uniformly.

### 3. No changes to existing fixtures, schemas, or OpenAPI paths

The golden fixtures, JSON schemas, Perl contract model, and OpenAPI path declarations already existed and were already validated by `make test` (via `validate-contract.pl`). P3-006 adds the executable Go security suite that cross-validates these artifacts independently — recomputing hashes, diffs, and authorization decisions in Go rather than relying solely on the Perl model. No existing fixture or schema was modified.

### 4. Apply remains explicitly unimplemented

The OpenAPI descriptions for both `previewExactReplace` and `applyExactReplace` retain the "Contract skeleton only; this operationId and path do not claim a handler or requirement is implemented or complete" disclaimer. The production handler (`internal/api/translationapi/handler.go` `RegisterRoutes`) does NOT mount the exact-replace routes, and the operations registry (`internal/translations/operations.go`) contains no exact-replace entries. The suite pins both facts. Implementation is P4-007 scope.

## Alternatives considered

- **Implement the apply endpoint in P3-006:** rejected — the implementation plan explicitly defers apply to Phase 4 (P4-007) because it depends on the diff-receipt primitives (P4-003) and transactional outbox (P4-005/P4-006). Implementing apply without receipts would violate DFF-004/DFF-007.
- **Perl-only contract validation:** rejected — the Perl model in `validate-contract.pl` is contract-model evidence only (it explicitly disclaims proving a running server, database, or goroutine behavior). The Go suite provides independent recomputation of hashes, diffs, and authorization decisions against the real engine and real fixtures.
- **Skip the security suite and rely on `make test`:** rejected — the task's verification requires `make security SUITE=exact_replace_contract` as a distinct evidence kind. The security suite additionally proves the authorization boundary against the real engine on both backends, which the Perl model cannot do.

## Scope exclusions (deliberate)

- Apply endpoint implementation: P4-007 (Phase 4).
- Preview endpoint implementation: P4-002/P4-003 (Phase 4).
- Diff receipt primitives (opaque r1_ token issuance, 15-minute validity enforcement): P4-003.
- Transactional outbox integration and `environment-replaced` event: P4-005/P4-006.
- Live copy-receipt verification against revision vectors: P4-003.
- SPA/CLI diff/copy/replace clients: P4-008/P4-009.
