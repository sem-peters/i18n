#!/usr/bin/env bash
set -euo pipefail

# Runtime-only phase-control fixture. It sources the real 0.sh inspection and
# eligible-path logic, stubs unrelated suites/final aggregation, and invokes the
# real traceability wrapper. It never claims phase or product acceptance.
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$root_dir"
: "${FIXTURE_RUN_ID:?}"
: "${FIXTURE_PLAN_FILE:?}"
: "${FIXTURE_SPEC_FILE:?}"
: "${FIXTURE_ADDENDUM_FILE:?}"
: "${FIXTURE_VERIFICATION_FILE:?}"
: "${FIXTURE_NEGATIVE_EVIDENCE_FILE:?}"
: "${FIXTURE_TRACE_EVIDENCE:?}"
: "${FIXTURE_CAPTURE_FILE:?}"
: "${FIXTURE_EXPECT_INSPECTION:?}"
: "${FIXTURE_EXPECT_TRACE:?}"

# shellcheck source=scripts/phase-gate/0.sh
source "$root_dir/scripts/phase-gate/0.sh"

# Keep the fixture's externally bound run ID through the real gate initialization.
eval "$(declare -f gate_init | sed '1s/gate_init/gate_init_original/')"
gate_init() {
  gate_init_original "$@"
  gate_run_id="$FIXTURE_RUN_ID"
  export GATE_RUN_ID="$gate_run_id"
  gate_write_run_identity
}

run_direct_suite() {
  return 0
}

run_common_suite() {
  local name="$1"
  if [[ "$name" != traceability ]]; then
    return 0
  fi
  set +e
  env -u I18N_ARTIFACT_DIR -u I18N_SUMMARY_FILE -u I18N_SUITE_KIND -u I18N_SUITE_SELECTOR \
    I18N_EVIDENCE_DIR="$FIXTURE_TRACE_EVIDENCE" \
    I18N_PLAN_FILE="$plan_file" I18N_SPEC_FILE="$spec_file" \
    I18N_ADDENDUM_FILE="$FIXTURE_ADDENDUM_FILE" \
    I18N_TASK_EVIDENCE_FILE="$task_evidence_file" I18N_TASK_EVIDENCE_DIR="$task_evidence_dir" \
    I18N_VERIFICATION_FILE="$FIXTURE_VERIFICATION_FILE" \
    I18N_NEGATIVE_EVIDENCE_FILE="$FIXTURE_NEGATIVE_EVIDENCE_FILE" \
    I18N_PLAN_VALIDATOR="$root_dir/docs/validate-plan-traceability.js" \
    GATE_RUN_ID="$gate_run_id" \
    bash "$root_dir/scripts/traceability-check.sh" \
    > "$FIXTURE_TRACE_STDOUT" 2> "$FIXTURE_TRACE_STDERR"
  FIXTURE_TRACE_EXIT=$?
  set -e
  printf '%s\n' "$FIXTURE_TRACE_EXIT" > "$FIXTURE_TRACE_EXIT_FILE"
  return 0
}

finalize_gate() {
  ASSEMBLED_MANIFEST="$gate_evidence_dir/fixture-phase-manifest.json"
  ASSEMBLED_RESULT="$gate_evidence_dir/fixture-phase-result.json"
  ASSEMBLED_BACKENDS="$gate_evidence_dir/fixture-phase-backends.json"
  printf '{"fixture":true,"phaseAcceptanceClaimed":false}\n' > "$ASSEMBLED_MANIFEST"
  printf '{"fixture":true,"phaseAcceptanceClaimed":false}\n' > "$ASSEMBLED_RESULT"
  printf '[]\n' > "$ASSEMBLED_BACKENDS"
}

gate_finish() {
  local trace_exit="not-run"
  if [[ -f "$FIXTURE_TRACE_EXIT_FILE" ]]; then
    trace_exit="$(cat "$FIXTURE_TRACE_EXIT_FILE")"
  fi
  FIXTURE_CAPTURE_FILE="$FIXTURE_CAPTURE_FILE" FIXTURE_INSPECTION_FILE="$inspection_file" \
  FIXTURE_INSPECTION_EXIT="$inspection_exit" FIXTURE_TRACE_EXIT="$trace_exit" \
  FIXTURE_EXPECT_INSPECTION="$FIXTURE_EXPECT_INSPECTION" FIXTURE_EXPECT_TRACE="$FIXTURE_EXPECT_TRACE" \
  FIXTURE_RUN_ID="$FIXTURE_RUN_ID" node <<'NODE'
const fs = require('fs');
let inspection = null;
try { inspection = JSON.parse(fs.readFileSync(process.env.FIXTURE_INSPECTION_FILE, 'utf8')); } catch (_) {}
const inspectionExit = Number(process.env.FIXTURE_INSPECTION_EXIT);
const traceText = process.env.FIXTURE_TRACE_EXIT;
const traceExit = traceText === 'not-run' ? null : Number(traceText);
const inspectionMatches = process.env.FIXTURE_EXPECT_INSPECTION === 'eligible'
  ? inspectionExit === 0 && inspection && inspection.ok === true && (inspection.blockers || []).length === 0
  : inspectionExit !== 0 || !inspection || inspection.ok !== true || (inspection.blockers || []).length > 0;
const traceMatches = process.env.FIXTURE_EXPECT_TRACE === 'not-run'
  ? traceExit === null
  : process.env.FIXTURE_EXPECT_TRACE === 'passed' ? traceExit === 0 : traceExit !== null && traceExit !== 0;
const capture = {
  schemaVersion: 'i18n.traceability-eligible-phase-fixture.v1',
  phaseAcceptanceClaimed: false,
  aggregateStubbed: true,
  unrelatedSuitesStubbed: true,
  runId: process.env.FIXTURE_RUN_ID,
  inspectionExit,
  inspectionOK: inspection && inspection.ok === true,
  inspectionBlockers: inspection && inspection.blockers || [],
  traceabilityExit: traceExit,
  mechanicsPassed: Boolean(inspectionMatches && traceMatches),
};
fs.writeFileSync(process.env.FIXTURE_CAPTURE_FILE, JSON.stringify(capture, null, 2) + '\n', {mode: 0o600});
process.exit(capture.mechanicsPassed ? 0 : 1);
NODE
}

main "$@"
