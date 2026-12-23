# Plan Traceability Verification

**Date:** 2026-12-22  
**Result:** **PASS for static plan/addendum graph, catalog, manifest, and semantic-rejection checks only.**  
**Evidence limit:** No implementation, production codec/read-view, real SQLite/PostgreSQL backend, security, performance, or phase-gate acceptance was executed. No task or requirement is marked complete and no checkbox was changed.

> **Current status (2026-12-23, round 3): `make traceability-check` PASSES.** The PASS in the header above remains the historical 2026-12-22 report result; the current pass is recorded in §9.8. Round 1 (commit `3be3704`) repaired the 23 ADR `Requirements` lines; round 2 (commit `a589c33`) applied the coordinator ruling's P1-002 and addendum P2-007 wording repairs and regenerated the negative-evidence fixture; round 3 applied the coordinator-approved one-line harness `matchingCodes` recording fix, regenerated the fixture, and added the `plan-traceability-evidence` PASS block in §9.8 below, whose hashes pin the then-current files. No round marked any task or requirement complete or changed any checkbox; `checkedTaskIds` remains `[]`.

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

## 9. 2026-12-23 traceability-check repair (docs-only) — changes, root cause, decisions, remaining blockers

This section is a dated addendum to the historical 2026-12-22 report above. It records a
pre-existing-breakage repair of `make traceability-check`. No task or requirement was marked
complete, no plan checkbox was checked or unchecked, and no validator/tooling file was modified.

### 9.1 What was changed

- 23 ADRs in `docs/adr/` — `0028`–`0048`, `0051`, `0052` — had `- **Requirements:**` header lines
  whose comma-separated entries carried trailing prose/parentheticals and task-shaped IDs
  (e.g. `API-008 (contributions; completion remains with P9-009 traceability)`,
  `AUTH-004 (API-key clause)`, `DOM-007..DOM-013`, `RT-001). Task reference only`).
  Each line was normalized to **bare comma-separated requirement IDs only**, exactly matching the
  plan `**REQ:**` catalog of the ADR's own task (cross-checked task by task against
  `docs/implementation-plan.md`).
- All removed prose was **moved verbatim** onto the same file's `- **Tasks/Evidence:**` line
  (parentheticals kept attached to the ID they annotated; trailing sentences kept as sentences).
  No information was deleted. Only lines 5–6 of each file changed (verified by diff).
- ADR-0053 and newer were not touched (already bare). ADR-0049/0050 use the `- **Task:**` form and
  never errored. ADRs 0001–0027 were not touched (their `;`-suffixed prose already parses cleanly).

Measured effect (both validators run directly against the current files):

| Measure | Base (before repair) | After ADR repair |
|---|---:|---:|
| Main validator errors | 24 | 3 |
| — `task-id-in-adr-requirements` (P9-009 on Requirements lines) | 21 | 0 |
| — `missing-required-task-boundary` / `missing-controlling-rule` (plan/addendum drift, §9.4) | 2 | 2 |
| — `verification-evidence-required` (report evidence block, §9.4) | 1 | 1 |
| Main validator `adrCatalogIssueCount` | 21 | 0 |
| Supplemental analysis errors | 29 | 1 |
| — `invalid-requirement-catalog-entry` (ADR Requirements lines) | 28 | 0 |
| Supplemental `ok` with verification not requested | false | **true (0 errors)** |
| `make traceability-check` blockers | 36 | 7 (all pre-existing codes; none new) |

### 9.2 Root-cause investigation: `validator-analysis-input-hash-mismatch`

- Not a stale cache, not different inputs, not an ordering issue: in the base run the plan and
  specification SHA-256 values were **identical** on both sides
  (plan `a9f10d0a…392171`, specification `22b5314e…85db6d` in both the main validator's
  `inputHashes` and the supplemental analysis's `plan.sha256`/`specification.sha256`).
- The blocker fired only on the addendum comparison. The wrapper's assessment compares
  `validator.inputHashes.addendumSha256` against `analysis.verification.addendumSha256`, and
  `analysis.verification` was `null` because the supplemental's `checkVerificationEvidence` bailed
  out at "verification report lacks a plan-traceability-evidence JSON block" — and the retained
  negative-evidence fixture `scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json`
  is **absent from the repository** (the `fixtures/` directory does not exist; the file is not
  git-tracked). Comparing a hash against `null` produced the mismatch blocker.
- Conclusion: the hash-mismatch blocker is **consequential to the missing verification-evidence
  chain**, not an independent input divergence. It clears only when a truthful PASS evidence chain
  exists (§9.4 item 3); no tooling change was made or needed.

### 9.3 Decisions and why

1. **No edits to `docs/implementation-plan.md` or `docs/implementation-plan-addendum.md`.** They are
   outside this repair task's authorized file set (`docs/adr/*.md`,
   `docs/plan-traceability-verification.md`, plus tooling only for a genuine root-cause bug), they
   are plan-owner/coordinator governing documents, and the coordinator convention is "do not
   reformat the plan document". The two remaining validator errors located there are data drift
   that only the plan owner should resolve (§9.4 items 1–2).
2. **No validator or tooling changes.** Investigation found no root-cause bug in
   `docs/validate-plan-traceability.js`, `scripts/traceability-check.sh`, or
   `scripts/phase-gate/verification-lib.cjs`: both validators correctly flag real data drift.
   Re-wording their hard-coded expectations to match drifted text would weaken the invariants,
   which this repair is explicitly forbidden to do.
3. **No `plan-traceability-evidence` JSON block was added to this report.** A valid block requires
   `status: "PASS"` plus a hash-matched retained negative-evidence fixture. The fixture is absent,
   and the harness that generates it (`scripts/phase-gate/tests/traceability-validation-test.cjs`)
   currently aborts at its first assertion ("unchecked current plan must remain valid") because of
   the plan/addendum drift in §9.4 — confirmed by running it (exit 1, AssertionError at line 165).
   Declaring PASS now would be a false attestation; declaring any other status, or a block without
   the fixture, would replace the single current `verification-evidence-required` error with several
   **new** error codes (`invalid-verification-evidence`, `verification-hash-mismatch`,
   `invalid-negative-evidence`), i.e. new errors versus the base state.
4. **No checkbox and no completion claims.** `checkedTaskIds` remains `[]`; requirement completion
   belongs to P9-009 only.

### 9.4 Remaining blockers (precise) and unblock path

> Round-1 record. Items 1–2 below were resolved in round 2 per the coordinator ruling (see §9.7); item 3 progressed (the fixture now exists) but is blocked by the new recording-mismatch blocker documented in §9.7.

1. **`missing-required-task-boundary` — P1-002, field `done`, value `audit schema`.** The
   validator hard-expects `expectText('P1-002', 'audit schema', 'done')`, but P1-002's Done-when
   text says "audit foundations" (the hyphenated "audit-schema" appears only in its Verify field).
   The 2026-12-22 report (§3) records P1-002 as "production DDL/migrations and audit schema only",
   so the committed plan wording drifted from the validator's pinned expectation. **Owner:** plan
   owner — restore the "audit schema" wording in P1-002's Done-when (or deliberately re-pin the
   validator expectation with plan-owner sign-off). Not fixed here: file outside the authorized set.
2. **`missing-controlling-rule` — `preserved-p2-007-delete`.** The validator requires an addendum
   line matching `/P2-007 environment-local \`deleteTranslation\`/`. No current line matches:
   addendum line 11 says "P2-007 environment-local translation deletes"
   (`deleteTranslationKey`/`deleteTranslationValue`, ratified from the contract-only placeholder
   `deleteTranslation`) and line 67 says "Existing P2-007 environment-local delete is preserved".
   **Owner:** plan owner/coordinator — restore a line with the expected literal wording (or
   re-word the validator rule with coordinator sign-off). Not fixed here: file outside the
   authorized set.
3. **`verification-evidence-required` — report lacks a valid `plan-traceability-evidence` JSON
   block**, because the retained negative-evidence fixture
   `scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json` does not exist.
   **Unblock path, in order:** (a) plan owner resolves items 1–2 above; (b) regenerate the fixture
   with `TRACEABILITY_EVIDENCE_OUTPUT=scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json node scripts/phase-gate/tests/traceability-validation-test.cjs`
   (it must exit 0 with `status: PASS`; today it aborts at its first assertion because of items 1–2);
   (c) add the `plan-traceability-evidence` JSON block (in its HTML-comment form) to this report
   with `status: "PASS"`
   and the then-current SHA-256 of plan/specification/addendum/validator/verification-lib/wrapper/
   negative-evidence; (d) re-run `make traceability-check`. Not fixed here: the fixture path is
   outside the authorized set and a PASS attestation would currently be false.
4. **Consequential blockers that clear automatically once items 1–3 are resolved:**
   `plan-validator-failed`, `plan-validator-status`, `plan-validator-errors`,
   `verification-evidence-required` (assessment-level), `validator-analysis-input-hash-mismatch`
   (see §9.2), `supplemental-traceability-failed`. `plan-validator-adr-catalog` is **already
   cleared** by the ADR repair in §9.1.

### 9.5 Current pinned-file identities (2026-12-23, post-repair)

> Round-1 snapshot. The plan and addendum hashes below changed in round 2 (wording repairs); current post-round-2 identities are in §9.7.

The verification-evidence schema pins the files below (ADR files are **not** pinned, so the §9.1
ADR repair invalidates no pinned hash):

| File | SHA-256 |
|---|---|
| `docs/implementation-plan.md` | `a9f10d0af613bf8aa51f8cd20ceff1cd18f340afce2388dc34cc87404a392171` |
| `docs/specification.md` | `22b5314e9fcb2492fbd4c6e5de5d3fda9192f7e421a62d10a77d03fb6a85db6d` |
| `docs/implementation-plan-addendum.md` | `9bc05ccc7fa5ad10a8362dddc832fb352ff9fb67cde5cc638c4ad3d8fcfd6850` |
| `docs/validate-plan-traceability.js` | `5ba76f2e995c0d2d04af9dceaa7af8202dfe99ea44e164f2b967696e2c2b9ecd` |
| `scripts/phase-gate/verification-lib.cjs` | `1faedecc73fc7597e0cb68f189fd625ad6cd618a09fe4c319254164c7ff08f40` |
| `scripts/traceability-check.sh` | `fe46d756bb0cdf0e0891c3f3258a24d99774c0c26702e903cfa92c3e4addb92e` |
| `scripts/phase-gate/tests/traceability-validation-test.cjs` | `15cde07dc82bb34d6b47b6b73445ba5d0360596f6d5d43b47a2e6f9d9c25df01` |
| `scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json` | **absent** (see §9.4 item 3) |

Note: the historical hashes in §2 of this report (e.g. plan `b5481786…`, addendum `ed303534…`,
validator `6e5f0e10…`) describe the 2026-12-22 report-time working tree, which differs from the
committed bytes above; that historical table was left untouched.

### 9.6 Final `make traceability-check` result (2026-12-23, post-repair)

`make traceability-check` still exits non-zero — exclusively due to the remaining blockers in
§9.4 (plan/addendum drift owned by the plan owner, and the absent negative-evidence fixture).
Blockers went from **36 (base) to 7 (final)**; every remaining blocker code already existed in the
base state and **no new error codes were introduced**. Eliminated: all 28
`invalid-requirement-catalog-entry` and the 1 `plan-validator-adr-catalog`. The verbatim final
output is retained in the repair session record (`.tmp/final-traceability-output.txt`, gitignored);
the final blocker inventory is:

- `plan-validator-failed`, `plan-validator-status`, `plan-validator-errors` — the main validator
  still exits 1 with exactly 3 errors: `missing-required-task-boundary` (P1-002 `audit schema`),
  `missing-controlling-rule` (`preserved-p2-007-delete`), `verification-evidence-required`
  (report evidence block); its `adrCatalogIssueCount` is now 0;
- `verification-evidence-required` ×2 — the main validator and the supplemental analysis each
  report the missing report evidence block (the supplemental's only remaining error; its ADR
  catalog is now clean and it returns `ok: true` when verification is not requested);
- `validator-analysis-input-hash-mismatch` — consequential, see §9.2 (plan/specification hashes
  match on both sides; only the addendum-vs-`null` comparison fires);
- `supplemental-traceability-failed` — consequential to the supplemental's single
  verification-evidence error.

### 9.7 Round 2 (2026-12-23, coordinator ruling) — wording alignment, fixture regeneration, and the remaining evidence-chain blocker

> Round-2 record. Its remaining blocker (the `matchingErrorCodes` recording mismatch) was resolved in round 3 per the coordinator ruling — see §9.8; `make traceability-check` now passes.

**Coordinator ruling (2026-12-23).** The coordinator authorized editing `docs/implementation-plan.md`
and `docs/implementation-plan-addendum.md` for exactly two wording repairs (below), then finishing
the evidence chain: regenerate the negative-evidence fixture with the documented command, add the
`plan-traceability-evidence` JSON block (HTML-comment form) with status PASS and the then-current
pinned hashes, and re-run `make traceability-check` — with the explicit instruction that if new
blockers appear behind the fixed ones, no attestations may be invented, only truthful fixes may be
made, and the remaining blocker list must be returned with analysis. This section is that record.

**Repair 1 — P1-002 "audit schema" (resolves §9.4 item 1).** In `docs/implementation-plan.md`,
P1-002's Done-when, the fragment `and audit foundations, while structure-projection` was changed to
`and the audit schema, while structure-projection` (the ruling's approved minimal wording; §3 of
this report records P1-002 as "production DDL/migrations and audit schema only"). All other pinned
phrases are preserved (`production DDL/migrations`, `not AuditAppender implementation`); no
checkbox, REQ, DEP, Area, or Verify text changed. Verified: the Done-when now contains the literal
`audit schema`, and the main validator run harness-style (plan/spec/addendum only) exits 0 with
status PASS, 0 errors, 102 tasks / 78 requirements / 244 DEP edges.

**Repair 2 — addendum P2-007 phrasing (resolves §9.4 item 2).** Addendum line 11 now begins
`- The existing **P2-007 environment-local \`deleteTranslation\`** flows (\`deleteTranslationKey\`/\`deleteTranslationValue\`, ratified from the contract-only placeholder \`deleteTranslation\` by P2-009/ADR-0036 — ...)`
(previously `**P2-007 environment-local translation deletes** (`). The pinned pattern
`/P2-007 environment-local \`deleteTranslation\`/ now matches exactly one line. The function names,
ratification provenance, P7-006 assignment, and no-generic-route sentence are unchanged, so the
semantic content is identical. Verified: all 28 required addendum rules still match and no
semantic-rejection pattern fires (main validator 0 errors); the supplemental analysis returns
`ok: true` with 0 errors when verification is not requested.

**Fixture regeneration (round-2 progress on §9.4 item 3).** Command:
`TRACEABILITY_EVIDENCE_OUTPUT=scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json node scripts/phase-gate/tests/traceability-validation-test.cjs`
→ **exit 0**, `status: PASS`, rejection 55/55, acceptance 6/6, supplemental 37/37 (98/98 cases
passed). Before the wording repairs the same harness aborted at its first assertion ("unchecked
current plan must remain valid"); the repairs are what unblocked it. Fixture SHA-256
`a093b17ea5fee8b946b1a6a7fbec475755503a7f25384e1085cc86751871a86f`; it pins the current
plan/specification/addendum/validator/verification-lib/wrapper/harness hashes (table below),
contains no `/tmp/` paths, and every recorded case has `passed: true`.

**Remaining blocker (new, behind the fixed ones) — harness/verifier `matchingErrorCodes` mismatch.**
`checkVerificationEvidence` (`scripts/phase-gate/verification-lib.cjs:454`) requires every
`rejectionResults` record to satisfy `matchingErrorCodes.includes(result.expected)`. The harness
(`scripts/phase-gate/tests/traceability-validation-test.cjs:35`) records `matchingErrorCodes` via
`error.code || error.value`. The validator emits semantic rejections as
`{code: 'semantic-rejection', value: '<specific code>'}` (`docs/validate-plan-traceability.js:521`),
so for the 16 semantic rejection cases the harness's filter matches on `error.value` but the record
keeps the generic `code` — `matchingErrorCodes: ["semantic-rejection"]` instead of the specific
expected code. The other 39 rejection records are unaffected (their `error.code` equals the expected
code). Empirically confirmed by calling `checkVerificationEvidence` directly against the
regenerated fixture with a candidate PASS block: **status FAIL, exactly 16
`invalid-negative-evidence` errors** ("rejection case <name> lacks its expected FAIL identity") —
incumbent-adr-0017, etag-v2, etag-v2-combined, p2-015, p2-016, fixture-only-completion,
result-expired-machine, retention-maximum, retention-combined, generic-deletion,
generic-deletion-combined, p1-002-appender, p1-002-appender-combined, configurable-presence,
initial-manifest, resolved-logout-blocker. All hash pins, case counts, and `passed` flags validate
cleanly; the mismatch is purely the recorded identity format.

**What was NOT done, and why (per the ruling's no-invented-attestations instruction).**
- No `plan-traceability-evidence` block was added to this report: with the verifier returning FAIL
  on the fixture, a `status: "PASS"` block would be a false attestation, and any other status would
  only introduce new error codes.
- The fixture was not hand-edited: it is committed exactly as the harness produced it (chain of
  custody); editing `matchingErrorCodes` by hand would fabricate evidence records.
- No tooling file was modified: the mismatch lives in the harness (recording), the verification
  library (expectation), or the validator (emission format) — all outside the ruling's authorized
  edits, and which side to correct is a design decision for the coordinator.

**Recommended fix (for coordinator ruling).** One-line harness recording fix at
`traceability-validation-test.cjs:35`: record the matched identity, e.g. replace
`.map((error) => error.code || error.value)` with
`.map((error) => (error.code === expected ? error.code : error.value))`, so semantic cases record
the specific code the filter actually matched. Then regenerate the fixture (same command — note it
pins `testHarnessSha256`, so any harness edit requires regeneration), add the PASS evidence block
with the then-current hashes (fields per `checkVerificationEvidence`: `schemaVersion`, `status`,
`planSha256`, `specificationSha256`, `addendumSha256`, `validatorSha256`,
`verificationLibrarySha256`, `wrapperSha256`, `negativeEvidenceSha256`, `negativeEvidencePath`),
and re-run `make traceability-check`. Alternatives with larger blast radius: relax the verifier to
accept the generic `semantic-rejection` code (loses the specific identity the verifier exists to
pin), or change the validator to emit specific codes directly (changes the error-code surface other
consumers parse).

**Current pinned-file identities (post-round-2).**

| File | SHA-256 |
|---|---|
| `docs/implementation-plan.md` | `c527c2ce747169bfd76b2bfe7b72e7c575856fa53b180b47a419ef36baf6a5e0` |
| `docs/specification.md` | `22b5314e9fcb2492fbd4c6e5de5d3fda9192f7e421a62d10a77d03fb6a85db6d` |
| `docs/implementation-plan-addendum.md` | `cf478ff92a65a5a6fea42685d7be1e31b40d6def261c56c0131e76b4d8d644bf` |
| `docs/validate-plan-traceability.js` | `5ba76f2e995c0d2d04af9dceaa7af8202dfe99ea44e164f2b967696e2c2b9ecd` |
| `scripts/phase-gate/verification-lib.cjs` | `1faedecc73fc7597e0cb68f189fd625ad6cd618a09fe4c319254164c7ff08f40` |
| `scripts/traceability-check.sh` | `fe46d756bb0cdf0e0891c3f3258a24d99774c0c26702e903cfa92c3e4addb92e` |
| `scripts/phase-gate/tests/traceability-validation-test.cjs` | `15cde07dc82bb34d6b47b6b73445ba5d0360596f6d5d43b47a2e6f9d9c25df01` |
| `scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json` | `a093b17ea5fee8b946b1a6a7fbec475755503a7f25384e1085cc86751871a86f` |

**Round-2 `make traceability-check` result.** Still exits non-zero, exclusively on the
verification-evidence chain: the main validator now reports exactly 1 error
(`verification-evidence-required` — report evidence block absent; `adrCatalogIssueCount` 0) and the
supplemental exactly 1 error (same), so the blockers are `plan-validator-failed`,
`plan-validator-status`, `plan-validator-errors`, `verification-evidence-required` ×2,
`validator-analysis-input-hash-mismatch` (consequential, §9.2), and
`supplemental-traceability-failed` — 7 blockers, all pre-existing codes, none new. The plan/addendum
drift blockers (§9.4 items 1–2) are gone. If the recommended harness fix lands and the fixture is
regenerated, adding the PASS block should clear the entire remaining list; that final step was not
performed here because the chain does not currently validate (see above). Verbatim output is
retained in the repair session record (`.tmp/r2-final-traceability-output.txt`, gitignored).

### 9.8 Round 3 (2026-12-23, coordinator ruling) — harness recording fix, fixture regeneration, PASS evidence block, and final PASS

**Coordinator ruling (2026-12-23, round 3).** The coordinator approved the one-line harness
recording fix recommended in §9.7 (tooling bug fix, minimal blast radius; validator and verifier
untouched), then instructed: regenerate the fixture (mandatory — it pins `testHarnessSha256`),
add the `plan-traceability-evidence` JSON block with status PASS and all fields
`checkVerificationEvidence` requires, run `make traceability-check`, log the ruling here, and
commit. This section is that record.

**Harness fix (the only tooling change).** In `scripts/phase-gate/tests/traceability-validation-test.cjs`,
`matchingCodes` (line 35) changed from `.map((error) => error.code || error.value)` to
`.map((error) => (error.code === expected ? error.code : error.value))` — recording the identity the
filter actually matched. `errorCodes` (line 34) is untouched, as instructed. Effect: the 16 semantic
rejection records now carry their specific expected code (e.g. `incumbent-adr-0017-approval`)
instead of the generic `semantic-rejection`; the verifier still requires exitCode 1, status FAIL,
`passed: true`, and the expected identity present — the evidence is more precise, not weaker.
`node --check` passes; the diff is exactly one line.

**Fixture regeneration (mandatory).** Command:
`TRACEABILITY_EVIDENCE_OUTPUT=scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json node scripts/phase-gate/tests/traceability-validation-test.cjs`
→ **exit 0**, `status: PASS`, rejection 55/55, acceptance 6/6, supplemental 37/37 (98/98). All 55
rejection records now satisfy the verifier identity check (0 failures, previously 16). New fixture
SHA-256 `4d3d6c6fddc6952c3d110b51b18b28d63cf2a723a955c3abbe20496519e46fb1`; it pins the new
`testHarnessSha256` `ff8aec5eb0e17befe4fc986697c9f1b678842018de7f6875bd3bf98569cc684e`.

**Evidence block.** Pre-verified by calling `checkVerificationEvidence` directly against the
regenerated fixture with this exact block: status PASS, 0 errors. The block below is the only
`plan-traceability-evidence` HTML comment in this report; its hashes pin the then-current files
(listed in the table beneath it). The report's own hash is deliberately not embedded (it is not a
checked field and would be self-referential).

<!-- plan-traceability-evidence
{
  "schemaVersion": "i18n.plan-traceability-verification.v1",
  "status": "PASS",
  "planSha256": "c527c2ce747169bfd76b2bfe7b72e7c575856fa53b180b47a419ef36baf6a5e0",
  "specificationSha256": "22b5314e9fcb2492fbd4c6e5de5d3fda9192f7e421a62d10a77d03fb6a85db6d",
  "addendumSha256": "cf478ff92a65a5a6fea42685d7be1e31b40d6def261c56c0131e76b4d8d644bf",
  "validatorSha256": "5ba76f2e995c0d2d04af9dceaa7af8202dfe99ea44e164f2b967696e2c2b9ecd",
  "verificationLibrarySha256": "1faedecc73fc7597e0cb68f189fd625ad6cd618a09fe4c319254164c7ff08f40",
  "wrapperSha256": "fe46d756bb0cdf0e0891c3f3258a24d99774c0c26702e903cfa92c3e4addb92e",
  "testHarnessSha256": "ff8aec5eb0e17befe4fc986697c9f1b678842018de7f6875bd3bf98569cc684e",
  "negativeEvidenceSha256": "4d3d6c6fddc6952c3d110b51b18b28d63cf2a723a955c3abbe20496519e46fb1",
  "negativeEvidencePath": "scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json"
}
-->

**Pinned-file identities at attestation time (round 3).**

| File | SHA-256 |
|---|---|
| `docs/implementation-plan.md` | `c527c2ce747169bfd76b2bfe7b72e7c575856fa53b180b47a419ef36baf6a5e0` |
| `docs/specification.md` | `22b5314e9fcb2492fbd4c6e5de5d3fda9192f7e421a62d10a77d03fb6a85db6d` |
| `docs/implementation-plan-addendum.md` | `cf478ff92a65a5a6fea42685d7be1e31b40d6def261c56c0131e76b4d8d644bf` |
| `docs/validate-plan-traceability.js` | `5ba76f2e995c0d2d04af9dceaa7af8202dfe99ea44e164f2b967696e2c2b9ecd` |
| `scripts/phase-gate/verification-lib.cjs` | `1faedecc73fc7597e0cb68f189fd625ad6cd618a09fe4c319254164c7ff08f40` |
| `scripts/traceability-check.sh` | `fe46d756bb0cdf0e0891c3f3258a24d99774c0c26702e903cfa92c3e4addb92e` |
| `scripts/phase-gate/tests/traceability-validation-test.cjs` | `ff8aec5eb0e17befe4fc986697c9f1b678842018de7f6875bd3bf98569cc684e` |
| `scripts/phase-gate/tests/fixtures/plan-traceability-negative-evidence.json` | `4d3d6c6fddc6952c3d110b51b18b28d63cf2a723a955c3abbe20496519e46fb1` |

**Scope notes.** The attestation covers static plan/addendum graph, catalog, manifest,
semantic-rejection, ADR-catalog, and verification-evidence checks only — exactly the evidence limit
stated in the header. No implementation, backend, security, performance, or phase-gate acceptance is
claimed; no task or requirement is marked complete (`checkedTaskIds` is `[]`); no checkbox was
changed in any round. Any future edit to a pinned file invalidates this block and the fixture and
requires regenerating both (fixture first, then this block) before the check can pass again.

**Final result (round 3).** `make traceability-check` exits **0** with `"status":"passed"`,
`"blockers":[]`, `validatorExitCode: 0`, `analysisExitCode: 0`,
`"acceptance_status":"passed"`, `"acceptance_eligible":true`, `requirementCount: 78`,
`taskCount: 102`, `dependencyEdgeCount: 244`, `checkedTaskIds: []`, and
`negativeEvidenceSha256` matching the regenerated fixture (`4d3d6c6f…19e46fb1`). Across the three
rounds the blocker count went 36 (base) → 7 (round 1) → 7 (round 2, all verification-chain) → 0
(round 3). Verbatim output is retained in the repair session record
(`.tmp/r3-final-traceability-output.txt`, gitignored).
