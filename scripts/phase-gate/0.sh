#!/usr/bin/env bash
set -euo pipefail

# shellcheck source=scripts/phase-gate/common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

resolve_gate_path() {
  node -e 'console.log(require("path").resolve(process.argv[1]))' "$1"
}

write_inspection_meta() {
  local meta_file="$1"
  local inspection_file="$2"
  local exit_code="$3"
  GATE_META_FILE="$meta_file" GATE_RUN_ID="$gate_run_id" \
  GATE_INSPECTION_FILE="$inspection_file" GATE_INSPECTION_EXIT="$exit_code" \
    node <<'NODE'
const fs = require('fs');
const crypto = require('crypto');
const file = process.env.GATE_INSPECTION_FILE;
const meta = {schemaVersion: 'i18n.inspection-meta.v1', runId: process.env.GATE_RUN_ID,
  inspectionPath: file, inspectionSha256: crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex'),
  exitCode: Number(process.env.GATE_INSPECTION_EXIT), createdAt: new Date().toISOString()};
fs.writeFileSync(process.env.GATE_META_FILE, JSON.stringify(meta, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$meta_file"
}

write_preflight_config() {
  local config_file="$1"
  GATE_CONFIG_FILE="$config_file" GATE_ROOT_DIR="$gate_root_dir" \
  GATE_STORAGE_SUMMARY="${I18N_PHASE_GATE_STORAGE_SUMMARY:-${I18N_STORAGE_SMOKE_SUMMARY:-${I18N_BENCHMARK_SMOKE_SUMMARY:-}}}" \
  GATE_PRODUCT_EVIDENCE="${I18N_PHASE_GATE_PRODUCT_READ_VIEW_EVIDENCE:-${I18N_PRODUCT_READ_VIEW_EVIDENCE:-}}" \
  GATE_COMPOSITION_EVIDENCE="${I18N_PHASE_GATE_RUNNER_COMPOSITION_EVIDENCE:-${I18N_RUNNER_COMPOSITION_EVIDENCE:-}}" \
    node <<'NODE'
const fs = require('fs');
const path = require('path');
const root = process.env.GATE_ROOT_DIR;
const resolve = (value) => value ? path.resolve(root, value) : '';
const config = {rootDir: root,
  storage: {commandPath: resolve('cmd/backendsmoke/main.go'), wrapperPath: resolve('scripts/benchmark/benchmark_smoke.sh'), summaryPath: resolve(process.env.GATE_STORAGE_SUMMARY)},
  product: {canonicalPaths: ['internal/canonical/canonical.go', 'internal/canonical/snapshot.go', 'benchmark/datasetadapter/cjson_view.go', 'benchmark/datasetadapter/cjson_adapter.go'].map(resolve), evidencePath: resolve(process.env.GATE_PRODUCT_EVIDENCE)},
  composition: {evidencePath: resolve(process.env.GATE_COMPOSITION_EVIDENCE)},
};
fs.writeFileSync(process.env.GATE_CONFIG_FILE, JSON.stringify(config, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$config_file"
}

native_evidence_dir() {
  local parent="$1"
  local child
  child="$(find "$parent" -mindepth 1 -maxdepth 1 -type d -print 2>/dev/null | sort | tail -1)"
  if [[ -n "$child" ]]; then printf '%s\n' "$child"; else printf '%s\n' "$parent"; fi
}

write_suite_record() {
  local record_file="$1"
  local meta_file="$2"
  local name="$3"
  local kind="$4"
  local selector="$5"
  local command_exit="$6"
  local validation_exit="$7"
  local suite_dir="$8"
  local evidence_dir="$9"
  local script_path="${10}"
  local command_text="${11}"
  local error_code="${12:-}"
  local error_message="${13:-}"
  GATE_RECORD_FILE="$record_file" GATE_META_FILE="$meta_file" GATE_RUN_ID="$gate_run_id" \
  GATE_RECORD_NAME="$name" GATE_RECORD_KIND="$kind" GATE_RECORD_SELECTOR="$selector" \
  GATE_RECORD_EXIT="$command_exit" GATE_RECORD_VALIDATION_EXIT="$validation_exit" \
  GATE_RECORD_SUITE_DIR="$suite_dir" GATE_RECORD_EVIDENCE_DIR="$evidence_dir" \
  GATE_RECORD_SCRIPT="$script_path" GATE_RECORD_COMMAND="$command_text" \
  GATE_RECORD_ERROR_CODE="$error_code" GATE_RECORD_ERROR_MESSAGE="$error_message" \
  GATE_RECORD_DIRECT_POLICY="${direct_policy:-}" GATE_RECORD_OUTPUT_PATTERN="${direct_output_pattern:-}" \
  GATE_RECORD_ALLOW_EMPTY="${direct_allow_empty:-0}" GATE_RECORD_FORBIDDEN_PATTERN="${direct_forbidden_pattern:-}" \
  GATE_ROOT_DIR="$gate_root_dir" node <<'NODE'
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const dir = process.env.GATE_RECORD_SUITE_DIR;
const kind = process.env.GATE_RECORD_KIND;
const direct = kind === 'direct';
const missing = kind === 'not_implemented';
const summaryPath = direct || missing ? null : path.join(dir, 'raw-summary.json');
const validatedSummaryPath = direct || missing ? null : path.join(dir, 'validated-summary.json');
const directEvidencePath = direct ? path.join(dir, 'direct-evidence.json') : null;
const stdoutPath = path.join(dir, 'stdout.log');
const stderrPath = path.join(dir, 'stderr.log');
const hash = (file) => { if (!file) return null; try { return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex'); } catch (_) { return null; } };
const directPolicy = process.env.GATE_RECORD_DIRECT_POLICY || '';
const outputPattern = process.env.GATE_RECORD_OUTPUT_PATTERN || '';
const allowEmptyOutput = process.env.GATE_RECORD_ALLOW_EMPTY === '1';
const forbiddenPattern = process.env.GATE_RECORD_FORBIDDEN_PATTERN || '';
const common = {runId: process.env.GATE_RUN_ID, name: process.env.GATE_RECORD_NAME,
  kind, selector: process.env.GATE_RECORD_SELECTOR,
  exitCode: Number(process.env.GATE_RECORD_EXIT), validationExit: Number(process.env.GATE_RECORD_VALIDATION_EXIT),
  summaryPath, validatedSummaryPath, validationMetaPath: process.env.GATE_META_FILE, directEvidencePath,
  stdoutPath, stderrPath, evidenceDir: process.env.GATE_RECORD_EVIDENCE_DIR,
  rootDir: process.env.GATE_ROOT_DIR, scriptPath: process.env.GATE_RECORD_SCRIPT || null,
  scriptSha256: process.env.GATE_RECORD_SCRIPT ? hash(process.env.GATE_RECORD_SCRIPT) : null,
  command: process.env.GATE_RECORD_COMMAND, errorCode: process.env.GATE_RECORD_ERROR_CODE || null,
  errorMessage: process.env.GATE_RECORD_ERROR_MESSAGE || null, directPolicy, outputPattern,
  allowEmptyOutput, forbiddenPattern, createdAt: new Date().toISOString()};
fs.writeFileSync(process.env.GATE_RECORD_FILE, JSON.stringify(common, null, 2) + '\n', {mode: 0o600});
if (direct) {
  const evidence = {schemaVersion: 'i18n.direct-command-evidence.v1', fresh: true,
    runId: common.runId, name: common.name, kind, selector: common.selector,
    command: common.command, exitCode: common.exitCode, directPolicy, outputPattern,
    allowEmptyOutput, forbiddenPattern, stdoutPath, stderrPath,
    stdoutSha256: hash(stdoutPath), stderrSha256: hash(stderrPath), createdAt: common.createdAt};
  fs.writeFileSync(directEvidencePath, JSON.stringify(evidence, null, 2) + '\n', {mode: 0o600});
}
const meta = {schemaVersion: 'i18n.validation-meta.v1', runId: common.runId, name: common.name,
  kind, selector: common.selector, validationExit: common.validationExit,
  exitCode: common.exitCode, summaryPath, validatedSummaryPath, directEvidencePath,
  summarySha256: hash(summaryPath), validatedSummarySha256: hash(validatedSummaryPath),
  stdoutSha256: hash(stdoutPath), stderrSha256: hash(stderrPath),
  evidenceDir: common.evidenceDir, scriptPath: common.scriptPath, scriptSha256: common.scriptSha256,
  directPolicy, outputPattern, allowEmptyOutput, forbiddenPattern,
  errorCode: common.errorCode, errorMessage: common.errorMessage, createdAt: common.createdAt};
fs.writeFileSync(process.env.GATE_META_FILE, JSON.stringify(meta, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$record_file" "$meta_file" "$suite_dir/direct-evidence.json" 2>/dev/null || true
}

run_missing_suite() {
  direct_policy="" direct_output_pattern="" direct_allow_empty=0 direct_forbidden_pattern=""
  local name="$1"
  local kind="$2"
  local selector="$3"
  local interface_path="$4"
  local message="$5"
  local suite_dir="$gate_evidence_dir/suites/$name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  printf '%s\n' "$message" > "$suite_dir/stdout.log"
  printf '%s\n' "$message" > "$suite_dir/stderr.log"
  printf '3\n' > "$suite_dir/exit-code"
  write_suite_record "$suite_dir/suite-record.json" "$suite_dir/validation-meta.json" \
    "$name" not_implemented "$selector" 3 -1 "$suite_dir" "$suite_dir" "$interface_path" \
    "$interface_path" required-check-not-implemented "$message"
  chmod 600 "$suite_dir/stdout.log" "$suite_dir/stderr.log" "$suite_dir/exit-code"
  printf 'suite %s exit=3 validation=-1 (not_implemented)\n' "$name" >&2
}

run_common_suite() {
  direct_policy="" direct_output_pattern="" direct_allow_empty=0 direct_forbidden_pattern=""
  local name="$1"
  local kind="$2"
  local selector="$3"
  local script="$4"
  shift 4
  if [[ ! -f "$script" || ! -x "$script" ]]; then
    run_missing_suite "$name" "$kind" "$selector" "$script" "$name: required executable is missing or not executable: $script"
    return 0
  fi
  local suite_dir="$gate_evidence_dir/suites/$name"
  local native_parent="$suite_dir/native-evidence"
  local summary_file="$suite_dir/raw-summary.json"
  local validated_file="$suite_dir/validated-summary.json"
  local validation_log="$suite_dir/validation.stderr.log"
  local stdout_file="$suite_dir/stdout.log"
  local stderr_file="$suite_dir/stderr.log"
  local command_exit=0
  local validation_exit=-1
  local evidence_dir
  local command_text
  mkdir -p "$suite_dir" "$native_parent"
  chmod 700 "$suite_dir" "$native_parent"
  command_text="$(printf '%q ' "$script" "$@")"
  set +e
  env -u I18N_ARTIFACT_DIR \
    I18N_SUMMARY_FILE="$summary_file" I18N_SUITE_KIND="$kind" I18N_SUITE_SELECTOR="$selector" \
    I18N_EVIDENCE_DIR="$native_parent" GATE_RUN_ID="$gate_run_id" \
    "$script" "$@" > "$stdout_file" 2> "$stderr_file"
  command_exit=$?
  set -e
  if [[ -s "$summary_file" ]]; then
    set +e
    go run ./scripts/build/summarycmd validate --file "$summary_file" \
      --exit-code "$command_exit" --expected-kind "$kind" --expected-suite "$selector" \
      > "$validated_file" 2> "$validation_log"
    validation_exit=$?
    set -e
  else
    validation_exit=4
    printf 'common summary is missing or empty: %s\n' "$summary_file" > "$validation_log"
  fi
  evidence_dir="$(native_evidence_dir "$native_parent")"
  printf '%s\n' "$command_exit" > "$suite_dir/exit-code"
  write_suite_record "$suite_dir/suite-record.json" "$suite_dir/validation-meta.json" \
    "$name" "$kind" "$selector" "$command_exit" "$validation_exit" "$suite_dir" "$evidence_dir" \
    "$script" "$command_text"
  chmod 600 "$stdout_file" "$stderr_file" "$suite_dir/exit-code" "$validation_log" "$validated_file" "$summary_file" 2>/dev/null || true
  printf 'suite %s exit=%s validation=%s summary=%s\n' "$name" "$command_exit" "$validation_exit" "$summary_file" >&2
}

run_direct_suite() {
  local name="$1"
  shift
  local suite_dir="$gate_evidence_dir/suites/$name"
  local stdout_file="$suite_dir/stdout.log"
  local stderr_file="$suite_dir/stderr.log"
  local command_exit=0
  local command_text
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  command_text="$(printf '%q ' "$@")"
  set +e
  (
    unset I18N_SUMMARY_FILE I18N_SUITE_KIND I18N_SUITE_SELECTOR I18N_ARTIFACT_DIR
    export GATE_RUN_ID="$gate_run_id"
    "$@"
  ) > "$stdout_file" 2> "$stderr_file"
  command_exit=$?
  set -e
  printf '%s\n' "$command_exit" > "$suite_dir/exit-code"
  write_suite_record "$suite_dir/suite-record.json" "$suite_dir/validation-meta.json" \
    "$name" direct "$name" "$command_exit" -1 "$suite_dir" "$suite_dir" "" "$command_text"
  chmod 600 "$stdout_file" "$stderr_file" "$suite_dir/exit-code"
  printf 'suite %s exit=%s validation=-1 (direct evidence only)\n' "$name" "$command_exit" >&2
}

adr_section14_probe() {
  node - "$gate_root_dir" <<'NODE'
const fs = require('fs');
const path = require('path');
const root = process.argv[2];
const spec = fs.readFileSync(path.join(root, 'docs/specification.md'), 'utf8');
const adr = fs.readFileSync(path.join(root, 'docs/adr/README.md'), 'utf8');
const section = spec.split(/^##\s+14\./m)[1] || '';
console.log(JSON.stringify({check: 'adr-section14', status: 'not_evaluated', section14Present: section.trim().length > 0,
  adrIndexPresent: adr.trim().length > 0,
  reason: 'ADR/section-14 publication is not reviewed machine-readable acceptance evidence; a validated evidence interface is required'}, null, 2));
NODE
}

finalize_gate() {
  local aggregate_file="$2"
  local aggregate_exit="$3"
  local backends_file="$4"
  local manifest_file="$gate_evidence_dir/phase-gate-evidence-manifest.json"
  local result_file="$gate_evidence_dir/phase-gate-0-result.json"
  set +e
  GATE_RUN_ID="$gate_run_id" GATE_INSPECTION_FILE="$inspection_file" \
  GATE_INSPECTION_EXIT="$inspection_exit" GATE_PREFLIGHT_FILE="$preflight_file" \
  GATE_PREFLIGHT_CONFIG="$preflight_config" GATE_PREFLIGHT_EXIT="$preflight_exit" GATE_AGGREGATE_FILE="$aggregate_file" \
  GATE_AGGREGATE_EXIT="$aggregate_exit" GATE_MANIFEST_FILE="$manifest_file" \
  GATE_RESULT_FILE="$result_file" GATE_BACKENDS_FILE="$backends_file" \
    node "$gate_root_dir/scripts/phase-gate/aggregate.cjs" finalize \
    > "$gate_evidence_dir/logs/phase-0-finalize.stdout.json" 2> "$gate_evidence_dir/logs/phase-0-finalize.stderr.log"
  local finalize_exit=$?
  set -e
  printf '%s\n' "$finalize_exit" > "$gate_evidence_dir/logs/phase-0-finalize.exit-code"
  chmod 600 "$manifest_file" "$result_file" "$backends_file" "$gate_evidence_dir/logs/phase-0-finalize.stdout.json" "$gate_evidence_dir/logs/phase-0-finalize.stderr.log" "$gate_evidence_dir/logs/phase-0-finalize.exit-code" 2>/dev/null || true
  if [[ ! -s "$result_file" || ! -s "$manifest_file" ]]; then
    printf '{"schemaVersion":"i18n.verification-evidence.v1","kind":"phase-gate","suite":"0","status":"failed","exitCode":1,"runId":"%s","blockers":[{"state":"failed","code":"finalize-failed","message":"could not assemble phase evidence"}]}\n' "$gate_run_id" > "$manifest_file"
    printf '{"schemaVersion":"i18n.phase-gate-result.v1","phase":0,"runId":"%s","status":"failed","acceptanceStatus":"blocked","blockers":[{"state":"failed","code":"finalize-failed","message":"could not assemble phase evidence"}],"evidenceManifestPath":"%s"}\n' "$gate_run_id" "$manifest_file" > "$result_file"
    printf '[]\n' > "$backends_file"
    chmod 600 "$manifest_file" "$result_file" "$backends_file"
  fi
  ASSEMBLED_MANIFEST="$manifest_file"
  ASSEMBLED_RESULT="$result_file"
  ASSEMBLED_BACKENDS="$backends_file"
}

main() {
  gate_init phase-gate 0
  local plan_file="${I18N_PLAN_FILE:-$gate_root_dir/docs/implementation-plan.md}"
  local spec_file="${I18N_SPEC_FILE:-$gate_root_dir/docs/specification.md}"
  local task_evidence_file="${I18N_TASK_EVIDENCE_FILE:-${I18N_PHASE_GATE_EVIDENCE_MANIFEST:-}}"
  local task_evidence_dir="${I18N_TASK_EVIDENCE_DIR:-${I18N_PHASE_GATE_TASK_EVIDENCE_DIR:-}}"
  plan_file="$(resolve_gate_path "$plan_file")"
  spec_file="$(resolve_gate_path "$spec_file")"

  inspection_file="$gate_evidence_dir/phase-0-task-inspection.json"
  inspection_meta="$gate_evidence_dir/phase-0-inspection-meta.json"
  inspection_stderr="$gate_evidence_dir/logs/phase-0-task-inspection.stderr.log"
  set +e
  GATE_PHASE=0 GATE_PLAN_FILE="$plan_file" GATE_SPEC_FILE="$spec_file" \
  GATE_TASK_EVIDENCE_FILE="$task_evidence_file" GATE_TASK_EVIDENCE_DIR="$task_evidence_dir" \
    node "$gate_root_dir/scripts/phase-gate/verification-lib.cjs" phase-tasks \
    > "$inspection_file" 2> "$inspection_stderr"
  inspection_exit=$?
  set -e
  if ! node -e 'JSON.parse(require("fs").readFileSync(process.argv[1],"utf8"))' "$inspection_file" >/dev/null 2>&1; then
    printf '{"schemaVersion":"i18n.phase-task-inspection.v1","phase":0,"ok":false,"tasks":[],"blockers":[{"code":"inspection-failed","message":"could not inspect P0-001..P0-008 checkbox and evidence state"}],"currentBenchmarkBlockers":[]}\n' > "$inspection_file"
    inspection_exit=4
  fi
  printf '%s\n' "$inspection_exit" > "$gate_evidence_dir/logs/phase-0-task-inspection.exit-code"
  write_inspection_meta "$inspection_meta" "$inspection_file" "$inspection_exit"
  chmod 600 "$inspection_file" "$inspection_stderr" "$gate_evidence_dir/logs/phase-0-task-inspection.exit-code"

  preflight_config="$gate_evidence_dir/phase-0-preflight-config.json"
  preflight_file="$gate_evidence_dir/phase-0-preflight.json"
  write_preflight_config "$preflight_config"
  set +e
  GATE_PREFLIGHT_CONFIG="$preflight_config" GATE_PREFLIGHT_FILE="$preflight_file" \
    node "$gate_root_dir/scripts/phase-gate/aggregate.cjs" preflight \
    > "$gate_evidence_dir/logs/phase-0-preflight.stdout.json" 2> "$gate_evidence_dir/logs/phase-0-preflight.stderr.log"
  preflight_exit=$?
  set -e
  if [[ ! -s "$preflight_file" ]]; then
    printf '{"schemaVersion":"i18n.phase-gate-preflight.v1","evaluationCompleted":false,"acceptanceEligible":false,"states":{},"blockers":[{"state":"failed","code":"preflight-failed","message":"preflight evaluation did not produce a result"}],"artifacts":[]}\n' > "$preflight_file"
    preflight_exit=4
  fi
  printf '%s\n' "$preflight_exit" > "$gate_evidence_dir/logs/phase-0-preflight.exit-code"
  chmod 600 "$preflight_config" "$preflight_file" "$gate_evidence_dir/logs/phase-0-preflight.stdout.json" "$gate_evidence_dir/logs/phase-0-preflight.stderr.log" "$gate_evidence_dir/logs/phase-0-preflight.exit-code"

  blocker_count="$(node -e 'const r=require(process.argv[1]); process.stdout.write(String((r.blockers||[]).length))' "$inspection_file")"
  requirements="$(node -e 'const r=require(process.argv[1]); const ids=new Set(); for(const t of r.tasks||[]) for(const id of t.requirements||[]) ids.add(id); process.stdout.write([...ids].sort().join(","))' "$inspection_file")"
  if [[ "$inspection_exit" -ne 0 || "$blocker_count" -gt 0 ]]; then
    empty_backends="$gate_evidence_dir/early-backends.json"
    printf '[]\n' > "$empty_backends"
    chmod 600 "$empty_backends"
    finalize_gate early "" "" "$empty_backends"
    final_status="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status)' "$ASSEMBLED_RESULT")"
    final_exit="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status === "passed" ? "0" : (r.status === "not_implemented" ? "3" : "1"))' "$ASSEMBLED_RESULT")"
    gate_finish "$final_status" phase_gate_blocked "Phase 0 is not eligible; task and evidence states are retained without inferring benchmark failure" "$final_exit" "$ASSEMBLED_RESULT" "" "$requirements"
  fi

  # Eligible path: direct script invocation gives each suite a fresh summary and
  # validation sidecar.  No nested dispatcher can replace the outer summary.
  run_direct_suite fast-tests make test
  run_direct_suite lint make lint
  run_direct_suite license make license
  run_direct_suite adr-section14 adr_section14_probe
  run_common_suite conformance-harness conformance harness_smoke "$gate_root_dir/scripts/conformance/harness_smoke.sh"
  run_common_suite benchmark-dataset benchmark dataset_validation "$gate_root_dir/scripts/benchmark/dataset_validation.sh"
  run_common_suite benchmark-smoke benchmark benchmark_smoke "$gate_root_dir/scripts/benchmark/benchmark_smoke.sh"
  run_common_suite benchmark-runner-composition benchmark runner_composition "$gate_root_dir/scripts/benchmark/runner_composition.sh"
  run_direct_suite contract bash docs/contract/tests/run.sh
  run_direct_suite spectral bash scripts/phase-gate/spectral-check.sh
  run_direct_suite architecture make test-architecture
  run_direct_suite release-matrix bash scripts/phase-gate/release-matrix-check.sh
  run_common_suite e2e-entry-smoke e2e entry_smoke "$gate_root_dir/scripts/e2e/entry_smoke.sh"
  run_common_suite security-entry-smoke security entry_smoke "$gate_root_dir/scripts/security/entry_smoke.sh"
  run_common_suite restore-sqlite restore-drill sqlite "$gate_root_dir/scripts/restore-drill/sqlite.sh"
  run_common_suite restore-postgres restore-drill postgres "$gate_root_dir/scripts/restore-drill/postgres.sh"
  run_common_suite traceability traceability-check traceability-check "$gate_root_dir/scripts/traceability-check.sh"

  aggregate_file="$gate_evidence_dir/phase-0-aggregation.json"
  aggregate_backends="$gate_evidence_dir/phase-0-aggregate-backends.json"
  set +e
  GATE_RUN_ID="$gate_run_id" GATE_INSPECTION_FILE="$inspection_file" \
  GATE_INSPECTION_META="$inspection_meta" GATE_INSPECTION_EXIT="$inspection_exit" \
  GATE_AGGREGATE_EXIT=0 GATE_SUITE_DIR="$gate_evidence_dir/suites" \
  GATE_AGGREGATE_FILE="$aggregate_file" GATE_BACKENDS_FILE="$aggregate_backends" \
    node "$gate_root_dir/scripts/phase-gate/aggregate.cjs" aggregate \
    > "$gate_evidence_dir/logs/phase-0-aggregation.stdout.json" 2> "$gate_evidence_dir/logs/phase-0-aggregation.stderr.log"
  aggregate_exit=$?
  set -e
  printf '%s\n' "$aggregate_exit" > "$gate_evidence_dir/logs/phase-0-aggregation.exit-code"
  chmod 600 "$aggregate_file" "$aggregate_backends" "$gate_evidence_dir/logs/phase-0-aggregation.stdout.json" "$gate_evidence_dir/logs/phase-0-aggregation.stderr.log" "$gate_evidence_dir/logs/phase-0-aggregation.exit-code" 2>/dev/null || true
  if [[ ! -s "$aggregate_file" ]]; then
    printf '{"schemaVersion":"i18n.phase-gate-aggregation.v1","phase":0,"ok":false,"status":"failed","blockers":[{"state":"failed","code":"aggregation-failed","message":"suite aggregation did not produce a result"}],"suites":[],"backends":[]}\n' > "$aggregate_file"
    printf '[]\n' > "$aggregate_backends"
    chmod 600 "$aggregate_file" "$aggregate_backends"
  fi
  finalize_gate eligible "$aggregate_file" "$aggregate_exit" "$aggregate_backends"
  final_status="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status)' "$ASSEMBLED_RESULT")"
  final_exit="$(node -e 'const r=require(process.argv[1]); process.stdout.write(r.status === "passed" ? "0" : (r.status === "not_implemented" ? "3" : "1"))' "$ASSEMBLED_RESULT")"
  if [[ "$final_status" == passed && ( "$inspection_exit" -ne 0 || "$preflight_exit" -ne 0 || "$aggregate_exit" -ne 0 ) ]]; then
    final_status=failed
    final_exit=1
  fi
  if [[ "$final_status" == passed && "$inspection_exit" -eq 0 && "$preflight_exit" -eq 0 && "$aggregate_exit" -eq 0 ]]; then
    gate_finish passed "" "Phase 0 passed only with fresh validated independent evidence" 0 "$ASSEMBLED_RESULT" "$ASSEMBLED_BACKENDS" "$requirements"
  fi
  gate_finish "$final_status" phase_gate_failed "Phase 0 did not pass; inspection.exit=$inspection_exit preflight.exit=$preflight_exit aggregate.exit=$aggregate_exit; see $ASSEMBLED_MANIFEST" "$final_exit" "$ASSEMBLED_RESULT" "" "$requirements"
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
