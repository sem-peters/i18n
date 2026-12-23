# Plan Traceability Verification

**Date:** 2026-12-22  
**Result:** **PASS for static plan/addendum graph, catalog, manifest, and semantic-rejection checks only.**  
**Evidence limit:** No implementation, production codec/read-view, real SQLite/PostgreSQL backend, security, performance, or phase-gate acceptance was executed. No task or requirement is marked complete and no checkbox was changed.

## 1. Actual inputs and outputs

The results below come from the current files and the passing outputs listed here:

- Plan: `docs/implementation-plan.md` — 102 tasks, all unchecked.
- Specification catalog: `docs/specification.md` — 78 requirement IDs; SHA-256 `22b5314e9fcb2492fbd4c6e5de5d3fda9192f7e421a62d10a77d03fb6a85db6d`.
- Addendum: `docs/implementation-plan-addendum.md`.
- Validator: `docs/validate-plan-traceability.js`.
- Full default validator JSON: `/tmp/opencode/plan-traceability/validation.final.json`.
- Full graph/catalog-only JSON: `/tmp/opencode/plan-traceability/validation.final.plan-only.json`.
- External negative-fixture results: `/tmp/opencode/plan-traceability/negative-fixture-results.json`.

The default validator scanned the current plan and addendum. The optional ADR catalog scan was not requested or run; its zero count is not ADR acceptance evidence.

## 2. Exact file and diff identities

| Artifact | Before / reference SHA-256 | Current SHA-256 | Diff lines | Diff SHA-256 |
|---|---|---|---:|---|
| `implementation-plan.md` | Frozen baseline `1fdeaa17a365e515950687b3e31937a43ca30ec530340edd84466c175ffaeb7a` | `b54817863b9a848e7fc448d71ecc9e36133edb6c2d1df85565b0ed6c707db831` | 148 | `463145dc37d40356704b3c1885366c55e414ec93b741768f329c915482e9852f` |
| `implementation-plan-addendum.md` | Pre-replacement `45197fb0f843f090b8b46d801944d04d2e714b444209a4786b6d9c7753d9eb50` | `ed3035349736422f4be7f8f4d72abbf1f72b6e2bdd0532c4ded4ecb41be4a023` | 131 | `8b95298e368a699e0a7ba967deea5fa028553599fde058b43d61a267a137a51a` |
| `validate-plan-traceability.js` | Pre-replacement `a9213abacba2634f56d5930b518f3628f3538d4787e816f62b62c9ba960fc9f1` | `6e5f0e10a944677dd1119ab4fe7f020a3b44c3ca3cc6ef7d2c849141ec1f1ced` | 851 | `279e2492f648ec51f03247bd1262883d8c0fbae0b2055dc1b5549dcce57daad7` |

Additional output identities:

| Output | SHA-256 |
|---|---|
| Default validator JSON | `6ca289786de1b735e0f551650d8bf4c20aef3a1f66a6df686fa58cd693b8dc83` |
| Graph/catalog-only validator JSON | `b80033e52bd7d18d23c6f1cacb9dfe23f29420112d02a482981cad8cf8b7ed84` |
| External negative-fixture JSON | `2a78c55799024d56357d2e26ce590598fd662155d931dd10fa6c727fe00b531a` |
| Pre-report `plan-traceability-verification.md` | `0d53a4688d9d47d95465865ea5a0c4a38fa1347840974b3e234f316f4b083196` |

The report's own final hash is deliberately not embedded in itself. Compute it after writing with the command in section 8; the final handoff records that value and the verification diff identity.

### Diff reproduction commands

Each `diff` exited **1**, meaning differences were found as expected; this is not a validator failure.

```bash
diff -u \
  --label a/docs/implementation-plan.md \
  --label b/docs/implementation-plan.md \
  /tmp/opencode/plan-traceability/implementation-plan.before.md \
  docs/implementation-plan.md \
  > /tmp/opencode/plan-traceability/implementation-plan.final.diff

diff -u \
  --label a/docs/implementation-plan-addendum.md \
  --label b/docs/implementation-plan-addendum.md \
  /tmp/opencode/plan-traceability/implementation-plan-addendum.pre-coordinator.md \
  docs/implementation-plan-addendum.md \
  > /tmp/opencode/plan-traceability/implementation-plan-addendum.final.diff

diff -u \
  --label a/docs/validate-plan-traceability.js \
  --label b/docs/validate-plan-traceability.js \
  /tmp/opencode/plan-traceability/validate-plan-traceability.pre-coordinator.js \
  docs/validate-plan-traceability.js \
  > /tmp/opencode/plan-traceability/validate-plan-traceability.final.diff

wc -l /tmp/opencode/plan-traceability/*.final.diff
sha256sum /tmp/opencode/plan-traceability/*.final.diff
```

## 3. Exact plan edit inventory

The 148-line plan diff changes the scope explanation and these task lines only:

`P0-002`, `P0-003`, `P1-002`, `P1-003`, `P1-004`, `P1-005`, `P1-006`, `P1-010`, `P2-001`, `P2-003`, `P2-006`, `P2-011`, `P2-012`, `P2-013`, `P3-001`, `P5-006`, `P6-005`, `P7-005`, `P7-006`, `P7-008`, `P9-001`, and `P9-009`.

| Area | Recorded edit |
|---|---|
| P0-002/P0-003 | Requirement-only REQ catalogs; section 14 remains in P0-002 done criteria; P0-003 gains API-002/DFF-004/TR-007/OPS-005 and exact-byte contract wording. |
| P1-002/P1-003/P1-004/P1-005 | P1-002 is production DDL/migrations and audit schema only; P1-003/P1-004 define action contracts/fixtures; P1-005 has DEP `P1-002, P1-003, P1-004` and owns the early durable AuditAppender/identity integration. |
| P1-006/P2-013 | P1-006 uses P1-003 users and remains internal persistence; P2-013 adds P1-007/P1-008/P1-009 and owns full aggregate orchestration. |
| P1-010/P2-006 | P1-010 adds P1-002 and requires extracted, completely revalidated current-production-DDL fixtures on both databases; P2-006 DEP is `P1-002, P1-009` and uses production migrations. Fixtures are not production/completion evidence. |
| P2-001/P2-011 | P2-001 owns public logout activation and narrow post-`self_logout` non-secret replay with 403/409/410 and no resurrection. P2-011 remains CLI-only with DEP `P1-004, P2-004, P2-009`. |
| P2-003/P7-006/P7-008 | Only the assigned REQ contributions were added: OPS-004 on all three; API-001/AUTH-003/DOM-011 on P7-006. |
| P2-012 | DEP is `P2-009, P1-005`; mutation auditing uses P1-005's early durable appender. |
| P3-001/P5-006/P6-005/P7-005 | Exact-byte ETag/reorder coherence, canonical `resultExpired`, and ephemeral presence replace contradictory plan wording. |
| P9-001/P9-009 | REQ-all forms are replaced by `SCOPE: functional-requirements` and `SCOPE: all-requirements`; P9-009 uses REQ `none`. The validator generates direct/scoped requirement manifests. |

P2-007 remains unchanged, including its environment-local delete. The plan still has 102 tasks and zero checked tasks.

## 4. Validator commands and measured results

```bash
node --check docs/validate-plan-traceability.js
node docs/validate-plan-traceability.js \
  > /tmp/opencode/plan-traceability/validation.final.json
node docs/validate-plan-traceability.js --plan-only \
  > /tmp/opencode/plan-traceability/validation.final.plan-only.json
node /tmp/opencode/plan-traceability/run-negative-fixtures.js
```

`node --check` exited 0. Both validator commands exited 0. The external negative-fixture harness exited 0 because every mutant was rejected as expected.

| Measure | Default plan + addendum | `--plan-only` |
|---|---:|---:|
| Status / exit | PASS / 0 | PASS / 0 |
| Tasks | 102 | 102 |
| Requirement IDs | 78 | 78 |
| Explicit DEP edges | 244 | 244 |
| Cycles | 0 | 0 |
| Checked tasks | 0 (`[]`) | 0 (`[]`) |
| Uncovered direct requirements | 0 (`[]`) | 0 (`[]`) |
| Errors / warnings | 0 / 0 | 0 / 0 |
| Semantic self-tests | 11/11 | 11/11 |
| Owned documents scanned | plan + addendum | none |

### Generated requirement manifests

| Manifest | Count | SHA-256 |
|---|---:|---|
| Complete direct/scoped requirement manifest | 78 requirements | `f33d2d43b92cc64c3aea0088fc2df32e2e83ed82a2f1b9a48ccb41b7fa3066ca` |
| `functional-requirements` scope | 57 | `accb34863894525ca764360ba42cbcb275a9128c44099fd4b2332c9224f2a11a` |
| `all-requirements` scope | 78 | `1458e13f6d60c49f40355a9f4610d37b65b6a103211e4753a02d33d0b7abf77b` |

The complete JSON manifest maps every requirement ID to its `directTasks` and `scopedTasks`. Direct coverage is 78/78. Scope-only links do not mask missing direct coverage: the external `scope-does-not-mask-direct-coverage` mutant removed DOM-002's only direct link and was rejected with `uncovered-requirement: DOM-002` even though final scopes still included it. REQ `none` and both SCOPE values passed without being treated as requirement IDs.

## 5. Semantic and graph rejection results

### Built-in semantic self-tests

All 11 passed; each affirmative bad statement produced its expected rejection code. Exact fixture names and expected/actual codes are preserved in `validation.final.json`; the table summarizes the categories without turning negative fixtures into plan tasks or blockers.

| Fixture | Expected code | Result |
|---|---|---|
| Incumbent ADR-0017 approval | `incumbent-adr-0017-approval` | PASS |
| Withdrawn validator approval | Expected rejection recorded in JSON | PASS |
| Forbidden task fixture A | `forbidden-task-reference` | PASS |
| Forbidden dependency fixture B | `forbidden-task-reference` | PASS |
| Fixture-only completion | `fixture-only-completion` | PASS |
| REQ-all | `req-all` | PASS |
| Snake-case machine result field | `result-expired-machine-spelling` | PASS |
| Retention maximum | `retention-maximum` | PASS |
| Configurable presence | `configurable-presence` | PASS |
| Fixture provenance negative fixture | `fixture-provenance` | PASS |
| Logout replay negative fixture | Expected rejection recorded in JSON | PASS |

These are negative fixtures only, not planned tasks, approved algorithms, or current blockers.

### External mutant run

The independent harness ran **21/21 passing rejections**. Every mutant exited 1 with validator status FAIL and contained its expected error.

- Semantic mutants: incumbent ADR-0017, withdrawn validator approval, both forbidden task references, fixture-only completion, REQ-all, snake-case machine result field, retention maximum, configurable presence, fixture provenance, and logout replay.
- Graph/catalog mutants: unknown dependency, duplicate task, self-dependency, forward-phase dependency, dependency cycle, unknown requirement, duplicate requirement, duplicate dependency, scope-masked direct coverage, and checked task.

Exact machine-readable results and matching errors are in `/tmp/opencode/plan-traceability/negative-fixture-results.json`, SHA-256 `2a78c55799024d56357d2e26ce590598fd662155d931dd10fa6c727fe00b531a`.

## 6. Independent semantic grep

This prohibited-pattern command exited **1 with no output**, meaning no matches in the current plan or addendum:

```bash
grep -nEi 'P2-01[56]|incumbent|result_expired|RETENTION maximum|initial[- ]manifest|later regeneration|regenerated later' \
  docs/implementation-plan.md docs/implementation-plan-addendum.md
```

A second exact stale-wording grep also exited **1 with no output**; its pattern and result are retained in the session command record rather than reproduced as plan content.

The required-rule grep exited **0**, with 4 matching lines in the plan and 9 in the addendum (13 total), covering ADR-0019/0017 authority, exact-byte ETag v1, `resultExpired`, no maximum/4,000-day retention, both final profile identities, P1-005 appender ownership, P2-001 logout ownership, and the limited CLT-005 blocker:

```bash
grep -cE 'ADR-0019 is controlling|ADR-0017 is non-normative|Exact-byte ETag algorithm v1|resultExpired|no maximum|4,000-day|1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34|2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc|P2-001 owns public logout|P1-005 owns the early durable|Native builds and unrelated translation commands are not blocked' \
  docs/implementation-plan.md docs/implementation-plan-addendum.md
```

Negative tokens intentionally present in validator self-tests and `/tmp` mutants are not current plan/addendum approvals.

## 7. Controlling profile identity and true open blockers

The addendum records the final normative ADR-0015/profile identity (with ADR-0020's narrow load-mechanics supersession):

- Profile SHA-256: `1c7624f513613b07bf3ee47b6d4e533e4eed15461b237d5809e50ee1bb1e0b34`.
- Operation/first-1,000 digest: `2a6603c448f0b9da4b647c41bd4998b421f2f862b13607fb4ead90d913da9cfc` (1,000 lines / 28,430 bytes).
- Corrected totals: 3,600,000 requests; 3,420,000 namespace reads; 144,000 metadata reads; 36,000 writes. Write ordinals `0..35999` have no repeats and represent all 20 locales; actual coordinate/per-locale coverage is separate.

These identities are recorded from the controlling handoff, not recomputed or claimed as a new benchmark run here.

### Open acceptance blockers (complete list)

1. **CLT-005 device/token contract:** the complete public CLI OIDC device/token routes, operationIds, state transitions, expiry/retry, refresh/revocation interaction, and API-008 exemption/idempotency mapping remain unassigned. Only affected device/token flows are blocked; native builds and unrelated translation commands are not blocked.
2. **Production codec/read-view:** production canonical JSON/NDJSON codecs and the required all-present/non-empty read view have not been implemented or accepted by this static work. Contract fixtures are not production evidence.
3. **Real backend/performance acceptance:** real SQLite/PostgreSQL conformance, security, recovery, performance, and phase-gate acceptance remain unexecuted here. Static PASS is not backend or performance evidence.

## 8. Post-write report identity

Run these commands after this report is written. The final handoff records their actual output; embedding the report's own hash inside the report would change that hash.

```bash
sha256sum docs/plan-traceability-verification.md

diff -u \
  --label a/docs/plan-traceability-verification.md \
  --label b/docs/plan-traceability-verification.md \
  /tmp/opencode/plan-traceability/plan-traceability-verification.pre-coordinator.md \
  docs/plan-traceability-verification.md \
  > /tmp/opencode/plan-traceability/plan-traceability-verification.final.diff

wc -l /tmp/opencode/plan-traceability/plan-traceability-verification.final.diff
sha256sum /tmp/opencode/plan-traceability/plan-traceability-verification.final.diff
```
