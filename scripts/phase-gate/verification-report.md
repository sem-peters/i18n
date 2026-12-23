# Verification-gate increment report

**Date:** 2026-12-22  
**Scope:** `scripts/traceability-check.sh` and `scripts/phase-gate/**` only  
**Phase 0 status:** **BLOCKED / not complete**

## Implemented

- `scripts/traceability-check.sh` invokes the plan owner's Node validator once,
  retains its raw JSON, stderr, command, and exact exit code, and independently
  checks the 78-ID specification/catalog relationship, requirement-only ADR
  catalogs, dependency cycles and unknown/task-shaped IDs, and unsafe checked
  tasks. It recomputes the normative first-1,000 operation serialization and
  verifies the pinned profile and operation SHA-256 identities.
- Traceability results use `i18n.verification-result.v1`, kind
  `traceability-check`, suite `traceability-check`, and an empty backend array.
  The result binds a retained machine-readable evidence manifest by absolute
  path and SHA-256. A static pass is not implementation or requirement
  completion evidence.
- `scripts/phase-gate/0.sh` inspects P0-001 through P0-008 before running any
  suite. Unchecked tasks and missing task-evidence manifests produce specific
  blockers and a failed `phase-gate`/`0` envelope with no invented backend legs.
- The eligible path records fast tests, dual-backend conformance harness smoke,
  dataset and benchmark suites, contract tests, pinned Spectral, architecture,
  exact release-matrix targets, and traceability. `aggregate.cjs` accepts only
  identity-validated child results and derives exact real SQLite/PostgreSQL legs
  from validated conformance evidence; synthetic or missing legs cannot pass.
- `common.sh` uses `summarycmd emit` and `summarycmd validate` with mandatory
  expected kind/suite, retains raw logs and artifacts, and creates private
  evidence directories/files (`0700`/`0600`). No fixed port is used.

## Exact current command results

The following are observed results, not claims about a future fully evidenced
state. Raw stdout/stderr and exit-code files are retained at the listed paths.

| Command | Exit | Observed result |
|---|---:|---|
| `bash scripts/traceability-check.sh` | 0 | `status: passed`, 78 requirements, `backends: []`; static traceability only |
| `make traceability-check` | 0 | Same common envelope through `run-suite.sh` |
| `bash scripts/phase-gate/0.sh` | 1 | `status: failed`, `error.code: phase_gate_blocked`, `backends: []` |
| `make phase-gate PHASE=0` | 2 | Make reports recipe error 1; the gate itself exited 1 and emitted the failed envelope |
| `bash -n ...` and `shellcheck ...` | 0 / 0 | No syntax or ShellCheck findings |
| `bash scripts/phase-gate/tests/verification-gates-test.sh` | 0 | Focused regression tests passed |

The final direct-run evidence is:

| Run | Evidence directory | Manifest SHA-256 |
|---|---|---|
| Phase 0 direct | `/tmp/opencode/i18n-final-phase0/phase-gate.0.LCLxfgd0` | `8f0702f0df6cab806958204545a3cc3fde669a70bec495f634ab5e97164c4607` |
| Traceability direct | `/tmp/opencode/i18n-final-traceability/traceability-check.traceability-check.8AFNq7nE` | `d9dff4b66f870fe98feb3048a7579ca146515972515c8264e05c6fcfb644f66c` |
| Phase 0 through Make | `/tmp/opencode/i18n-final-make-phase0/phase-gate.0.KKVWfbkK` | `ce36d50cf5b2706fb73b0384bcf2e9bc2cb3528dffb2888135d491361c4ff1ce` |
| Traceability through Make | `/tmp/opencode/i18n-final-make-traceability/traceability-check.traceability-check.iKDcrUXB` | `b8423ee2db13cc3c2c2b1b2e36a818b8385b93e6701284ca635c9bab9ffd9d6f` |

The corresponding raw command logs are `/tmp/opencode/i18n-final-phase0.stdout`,
`.stderr`, and `.exit-code` (and the equivalent `i18n-final-traceability`,
`i18n-final-make-phase0`, and `i18n-final-make-traceability` prefixes). The
focused test retained its raw logs and exact exit codes under
`/tmp/opencode/i18n-verification-gates-test.OKSMr9Ic`.

## Current Phase 0 blockers

Every one of these tasks is unchecked and has no accepted task-evidence
manifest: **P0-001, P0-002, P0-003, P0-004, P0-005, P0-006, P0-007, P0-008**.
The emitted blocker list contains one explicit `task-not-ready` entry for each.

Additional current product blockers recorded in the failed result are:

1. **Product read-view integration gap:** product CJSON read-view integration is
   incomplete; benchmark-owned JSON is not product CJSONv1 acceptance evidence.
2. **Real storage fixture command/wrapper gap:** the real storage-smoke
   command/wrapper and real SQLite/PostgreSQL execution evidence are incomplete.
3. Benchmark product CJSONv1 snapshot-schema/codec-conformance acceptance,
   real dual-backend acceptance, and measured performance/raw-target acceptance
   remain blocked.

No ADR, fixture, or profile publication was treated as task completion. No
checkbox was changed. No real backend suite was run on the ineligible current
path, so the phase envelope truthfully has `backends: []` and
`realBackends: []`.

## Focused tests

`scripts/phase-gate/tests/verification-gates-test.sh` covers:

- the current eight-task unchecked/evidence blocker state and current product
  blockers;
- a wrong profile SHA-256;
- a validator failure with its underlying exit code retained;
- an independently detected dependency cycle and unknown requirement;
- a valid 78-ID traceability manifest and manifest hash binding;
- missing suite evidence;
- valid and invalid expected envelope identity; and
- a temporary future-path aggregation policy fixture with exact dual legs.

The future-path fixture is test mechanics only, is stored under `/tmp/opencode`,
and is **not** product or backend acceptance evidence. No passed Phase 0 product
result was fabricated.

## Evidence needed before a future Phase 0 pass

Task owners can provide a central JSON manifest through
`I18N_PHASE_GATE_EVIDENCE_MANIFEST` (or `I18N_TASK_EVIDENCE_FILE`) or per-task
JSON files through `I18N_PHASE_GATE_TASK_EVIDENCE_DIR`. Checked tasks need
explicit passed status, retained hashed artifacts, and passed suite-envelope
paths/hashes; unresolved blockers, publication-only evidence, missing suites,
and unchecked dependencies fail closed. Once all eight tasks are eligible, the
gate runs the complete listed suite set and still requires meaningful phase
evidence plus exactly one real passed SQLite and one real passed PostgreSQL
leg. Failed and `not_implemented` outcomes remain non-pass.

See `PLAN-EDITOR-COORDINATION.md` for the concurrent validator observation and
the remaining plan-owner coordination boundary.
