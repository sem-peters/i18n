#!/usr/bin/env bash
# Shared identity, evidence, placeholder, and manifest-runner mechanics for
# conformance suite wrappers. This file is sourced, not executed directly.

# shellcheck shell=bash

conformance_absolute_path() {
  local value="$1"
  if [[ "$value" != /* ]]; then
    value="$conformance_invocation_cwd/$value"
  fi
  printf '%s\n' "$value"
}

conformance_reset_summary() {
  if [[ -z "${conformance_summary_file:-}" ]]; then
    echo "error: conformance summary path is not initialized" >&2
    return 2
  fi
  if [[ -L "$conformance_summary_file" || ( -e "$conformance_summary_file" && ! -f "$conformance_summary_file" ) ]]; then
    echo "error: summary path is not a regular file: $conformance_summary_file" >&2
    return 2
  fi
  # Remove the old directory entry before recreating it. A stale or preexisting
  # envelope must never be reused as evidence for this invocation.
  rm -f -- "$conformance_summary_file"
  ( set -o noclobber; : > "$conformance_summary_file" )
  chmod 600 "$conformance_summary_file"
}

conformance_finalize() {
  local status=$?
  trap - EXIT
  if [[ -n "${conformance_evidence_dir:-}" && -d "$conformance_evidence_dir" ]]; then
    if [[ -n "${conformance_summary_file:-}" && -f "$conformance_summary_file" && "$conformance_summary_file" != "$conformance_evidence_dir/wrapper-summary.json" ]]; then
      if ! cp -- "$conformance_summary_file" "$conformance_evidence_dir/wrapper-summary.json"; then
        echo "error: could not retain the final conformance summary" >&2
        if [[ "$status" -eq 0 ]]; then
          status=4
        fi
      fi
    fi
    find "$conformance_evidence_dir" -type d -exec chmod 700 {} + 2>/dev/null || true
    find "$conformance_evidence_dir" -type f -exec chmod 600 {} + 2>/dev/null || true
  fi
  if [[ -n "${conformance_artifact_dir:-}" && -d "$conformance_artifact_dir" && "$conformance_artifact_dir" != "${conformance_evidence_dir:-}" ]]; then
    find "$conformance_artifact_dir" -type d -exec chmod 700 {} + 2>/dev/null || true
    find "$conformance_artifact_dir" -type f -exec chmod 600 {} + 2>/dev/null || true
  fi
  printf 'conformance wrapper exit=%d suite=%s run_id=%s\n' \
    "$status" "${conformance_expected_suite:-unknown}" "${conformance_run_id:-unknown}" >&2
  printf 'conformance summary=%s\nconformance evidence=%s\nconformance artifacts=%s\n' \
    "${conformance_summary_file:-unknown}" "${conformance_evidence_dir:-unknown}" "${conformance_artifact_dir:-unknown}" >&2
  exit "$status"
}

conformance_load_plan_identity() {
  local suite="$1"
  local record
  if ! record="$(node - "$conformance_root_dir/docs/implementation-plan.md" "$suite" "$conformance_plan_file" <<'NODE'
const fs = require('fs');
const [planPath, suite, outputPath] = process.argv.slice(2);
const source = fs.readFileSync(planPath, 'utf8');
const taskPattern = /^- \[ \] \*\*(P\d+-\d+) — ([^*]+)\*\*([\s\S]*?)(?=^- \[ \] \*\*P|^\*\*Phase|^## |\Z)/gm;
const identities = new Map();
let match;
while ((match = taskPattern.exec(source)) !== null) {
  const [, task, title, body] = match;
  const reqMatch = body.match(/\*\*REQ:\*\*\s*([^.\n]+)/);
  if (!reqMatch) throw new Error(`${task} has no REQ field`);
  const reqText = reqMatch[1].trim();
  const requirements = reqText === 'none' ? [] : reqText.split(/,\s*/);
  for (const requirement of requirements) {
    if (!/^[A-Z][A-Z0-9]*-\d{3}$/.test(requirement) || /^P\d+-\d{3}$/.test(requirement)) {
      throw new Error(`${task} has invalid requirement ID ${JSON.stringify(requirement)}`);
    }
  }
  if (new Set(requirements).size !== requirements.length) {
    throw new Error(`${task} has duplicate requirement IDs`);
  }
  const scopeMatch = body.match(/\*\*SCOPE:\*\*\s*([^.\n]+)/);
  const scope = scopeMatch ? scopeMatch[1].trim() : '';
  for (const suiteMatch of body.matchAll(/make conformance SUITE=([A-Za-z0-9_-]+)/g)) {
    if (suiteMatch[1] !== suite) continue;
    const identity = {
      schemaVersion: 'i18n.conformance-plan-identity.v1',
      source: 'docs/implementation-plan.md',
      suite,
      task,
      title,
      requirements,
      scope: scope || null,
    };
    const key = JSON.stringify(identity);
    identities.set(key, identity);
  }
}
if (identities.size !== 1) {
  throw new Error(`expected one unambiguous plan identity for conformance suite ${JSON.stringify(suite)}, found ${identities.size}`);
}
const identity = [...identities.values()][0];
fs.writeFileSync(outputPath, JSON.stringify(identity, null, 2) + '\n', {mode: 0o600});
process.stdout.write([identity.task, identity.requirements.join(','), identity.scope || '', identity.title].join('\u001f'));
NODE
)"; then
    echo "error: could not derive plan identity for conformance suite $suite" >&2
    return 4
  fi
  local task requirements scope title
  IFS=$'\037' read -r task requirements scope title <<< "$record"
  conformance_task="$task"
  conformance_requirements="$requirements"
  conformance_scope="$scope"
  conformance_task_title="$title"
  chmod 600 "$conformance_plan_file"
  printf -v conformance_feature_blocker '%s' \
    "conformance suite '$suite' is owned by $conformance_task ('$conformance_task_title'), but the real feature suite is not implemented; the $conformance_task feature owner must implement and register it, then change only scripts/conformance/$suite.sh from not_implemented to manifest mode. No SQLite or PostgreSQL backend leg ran, and no dual-backend pass is claimed."
}

conformance_write_metadata() {
  local reason="$1"
  local mode="$2"
  local execution_status="$3"
  local exit_code="$4"
  local finished_at
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  CONFORMANCE_METADATA_RUN_ID="$conformance_run_id" \
  CONFORMANCE_METADATA_SCRIPT="$conformance_invocation_script" \
  CONFORMANCE_METADATA_CWD="$conformance_invocation_cwd" \
  CONFORMANCE_METADATA_SUITE="$conformance_expected_suite" \
  CONFORMANCE_METADATA_SUMMARY="$conformance_summary_file" \
  CONFORMANCE_METADATA_EVIDENCE="$conformance_evidence_dir" \
  CONFORMANCE_METADATA_ARTIFACTS="$conformance_artifact_dir" \
  CONFORMANCE_METADATA_STARTED="$conformance_started_at" \
  CONFORMANCE_METADATA_FINISHED="$finished_at" \
  CONFORMANCE_METADATA_PID="$$" \
  CONFORMANCE_METADATA_PLAN_FILE="$conformance_plan_file" \
  CONFORMANCE_METADATA_INVOCATION_FILE="$conformance_invocation_file" \
  CONFORMANCE_METADATA_RESULT_FILE="$conformance_result_file" \
  CONFORMANCE_METADATA_REASON="$reason" \
  CONFORMANCE_METADATA_FEATURE_BLOCKER="$conformance_feature_blocker" \
  CONFORMANCE_METADATA_MODE="$mode" \
  CONFORMANCE_METADATA_EXECUTION_STATUS="$execution_status" \
  CONFORMANCE_METADATA_EXIT_CODE="$exit_code" \
    node - "${conformance_invocation_args[@]}" <<'NODE'
const fs = require('fs');
const env = process.env;
const plan = JSON.parse(fs.readFileSync(env.CONFORMANCE_METADATA_PLAN_FILE, 'utf8'));
const supplied = name => Object.prototype.hasOwnProperty.call(process.env, name)
  ? {provided: true, value: process.env[name]}
  : {provided: false, value: null};
const invokedKind = supplied('I18N_SUITE_KIND');
const invokedSuite = supplied('I18N_SUITE_SELECTOR');
const invocation = {
  schemaVersion: 'i18n.conformance-invocation.v1',
  runId: env.CONFORMANCE_METADATA_RUN_ID,
  script: env.CONFORMANCE_METADATA_SCRIPT,
  arguments: process.argv.slice(2),
  cwd: env.CONFORMANCE_METADATA_CWD,
  pid: Number(env.CONFORMANCE_METADATA_PID),
  startedAt: env.CONFORMANCE_METADATA_STARTED,
  finishedAt: env.CONFORMANCE_METADATA_FINISHED,
  invoked: {
    kind: invokedKind.value,
    kindProvided: invokedKind.provided,
    suite: invokedSuite.value,
    suiteProvided: invokedSuite.provided,
  },
  expected: {kind: 'conformance', suite: env.CONFORMANCE_METADATA_SUITE},
  summaryFile: env.CONFORMANCE_METADATA_SUMMARY,
  evidenceDir: env.CONFORMANCE_METADATA_EVIDENCE,
  artifactDir: env.CONFORMANCE_METADATA_ARTIFACTS,
  recordedExitCode: Number(env.CONFORMANCE_METADATA_EXIT_CODE),
};
const result = {
  schemaVersion: 'i18n.conformance-wrapper-result.v1',
  runId: env.CONFORMANCE_METADATA_RUN_ID,
  wrapperMode: env.CONFORMANCE_METADATA_MODE,
  plan: plan,
  reason: env.CONFORMANCE_METADATA_REASON,
  featureBlocker: env.CONFORMANCE_METADATA_FEATURE_BLOCKER,
  execution: {
    status: env.CONFORMANCE_METADATA_EXECUTION_STATUS,
    requiredBackends: ['sqlite', 'postgres'],
    backendLegs: [],
    dualBackendPassClaimed: false,
  },
  invocation,
};
fs.writeFileSync(env.CONFORMANCE_METADATA_INVOCATION_FILE, JSON.stringify(invocation, null, 2) + '\n', {mode: 0o600});
fs.writeFileSync(env.CONFORMANCE_METADATA_RESULT_FILE, JSON.stringify(result, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$conformance_invocation_file" "$conformance_result_file"
}

conformance_emit_common() {
  local status="$1"
  local code="$2"
  local message="$3"
  local exit_code="$4"
  local mode="$5"
  local execution_status="$6"
  conformance_write_metadata "$message" "$mode" "$execution_status" "$exit_code" || return 4
  conformance_reset_summary || return 4
  local requirement_args=()
  if [[ -n "$conformance_requirements" ]]; then
    requirement_args=(--requirements "$conformance_requirements")
  fi
  if ! go run ./scripts/build/summarycmd emit \
    --kind conformance --suite "$conformance_expected_suite" --status "$status" \
    --error-code "$code" --error-message "$message" \
    "${requirement_args[@]}" --result-file "$conformance_result_file" \
    > "$conformance_summary_file"; then
    echo "error: could not emit the common conformance envelope for $conformance_expected_suite" >&2
    return 4
  fi
  chmod 600 "$conformance_summary_file"
}

conformance_init() {
  conformance_expected_suite="$1"
  conformance_invocation_cwd="$PWD"
  conformance_invocation_script="$0"
  conformance_root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
  cd "$conformance_root_dir"
  umask 077
  conformance_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

  if [[ -z "${I18N_SUMMARY_FILE:-}" ]]; then
    echo "error: I18N_SUMMARY_FILE is required" >&2
    return 2
  fi
  conformance_summary_file="$(conformance_absolute_path "$I18N_SUMMARY_FILE")"
  local summary_parent summary_base
  summary_parent="$(dirname "$conformance_summary_file")"
  summary_base="$(basename "$conformance_summary_file")"
  mkdir -p -- "$summary_parent"
  summary_parent="$(cd "$summary_parent" && pwd)"
  conformance_summary_file="$summary_parent/$summary_base"
  conformance_reset_summary || return $?

  if [[ -n "${I18N_EVIDENCE_DIR:-}" ]]; then
    conformance_evidence_dir="$(conformance_absolute_path "$I18N_EVIDENCE_DIR")"
    mkdir -p -- "$conformance_evidence_dir"
  else
    local evidence_parent="${TMPDIR:-}"
    if [[ -z "$evidence_parent" && -d /tmp/opencode ]]; then
      evidence_parent=/tmp/opencode
    fi
    evidence_parent="$(conformance_absolute_path "${evidence_parent:-/tmp}")"
    mkdir -p -- "$evidence_parent"
    conformance_evidence_dir="$(mktemp -d "$evidence_parent/$conformance_expected_suite.wrapper.XXXXXXXX")"
  fi
  chmod 700 "$conformance_evidence_dir"
  conformance_evidence_dir="$(cd "$conformance_evidence_dir" && pwd)"

  if [[ -n "${I18N_ARTIFACT_DIR:-}" ]]; then
    conformance_artifact_dir="$(conformance_absolute_path "$I18N_ARTIFACT_DIR")"
  else
    conformance_artifact_dir="$conformance_evidence_dir/artifacts"
  fi
  mkdir -p -- "$conformance_artifact_dir"
  chmod 700 "$conformance_artifact_dir"
  conformance_artifact_dir="$(cd "$conformance_artifact_dir" && pwd)"

  local nonce
  nonce="$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
  conformance_run_id="$conformance_expected_suite.$nonce.$$"
  conformance_plan_file="$conformance_evidence_dir/plan-identity.json"
  conformance_invocation_file="$conformance_evidence_dir/wrapper-invocation.json"
  conformance_result_file="$conformance_evidence_dir/wrapper-result.json"
  trap conformance_finalize EXIT

  conformance_load_plan_identity "$conformance_expected_suite" || return $?
}

conformance_record_native_execution() {
  local stage="$1"
  local build_exit="$2"
  local native_exit="$3"
  CONFORMANCE_NATIVE_RUN_ID="$conformance_run_id" \
  CONFORMANCE_NATIVE_SUITE="$conformance_expected_suite" \
  CONFORMANCE_NATIVE_STAGE="$stage" \
  CONFORMANCE_NATIVE_BUILD_COMMAND="$conformance_build_command" \
  CONFORMANCE_NATIVE_COMMAND="$conformance_native_command" \
  CONFORMANCE_NATIVE_BUILD_EXIT="$build_exit" \
  CONFORMANCE_NATIVE_EXIT="$native_exit" \
  CONFORMANCE_NATIVE_DIRECTORY="$conformance_native_dir" \
    node <<'NODE'
const fs = require('fs');
const path = require('path');
const env = process.env;
const directory = env.CONFORMANCE_NATIVE_DIRECTORY;
const execution = {
  schemaVersion: 'i18n.conformance-native-execution.v1',
  runId: env.CONFORMANCE_NATIVE_RUN_ID,
  kind: 'conformance',
  suite: env.CONFORMANCE_NATIVE_SUITE,
  stage: env.CONFORMANCE_NATIVE_STAGE,
  buildCommand: env.CONFORMANCE_NATIVE_BUILD_COMMAND,
  command: env.CONFORMANCE_NATIVE_COMMAND,
  buildExitCode: Number(env.CONFORMANCE_NATIVE_BUILD_EXIT),
  exitCode: Number(env.CONFORMANCE_NATIVE_EXIT),
  directory,
  buildStdout: path.join(directory, 'build.stdout.log'),
  buildStderr: path.join(directory, 'build.stderr.log'),
  stdout: path.join(directory, 'native.stdout.log'),
  stderr: path.join(directory, 'native.stderr.log'),
  summary: path.join(directory, 'native-summary.json'),
};
fs.writeFileSync(path.join(directory, 'native-execution.json'), JSON.stringify(execution, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$conformance_native_dir/native-execution.json"
}

# Run the existing strict cmd/conformance adapter. It alone decides whether real
# SQLite and PostgreSQL legs passed; this helper never synthesizes backend legs.
conformance_run_manifest() {
  conformance_native_dir="$conformance_evidence_dir/manifest"
  mkdir -p -- "$conformance_native_dir"
  chmod 700 "$conformance_native_dir"
  local go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
  local native_binary="$conformance_native_dir/conformance"
  printf -v conformance_build_command '%q ' "$go_binary" build -buildvcs=false -o "$native_binary" ./cmd/conformance
  conformance_build_command="${conformance_build_command% }"
  conformance_native_command=""
  printf '%s\n' "$conformance_build_command" > "$conformance_native_dir/build-command.txt"

  set +e
  "$go_binary" build -buildvcs=false -o "$native_binary" ./cmd/conformance \
    > "$conformance_native_dir/build.stdout.log" 2> "$conformance_native_dir/build.stderr.log"
  local build_exit=$?
  set -e
  cat "$conformance_native_dir/build.stdout.log" "$conformance_native_dir/build.stderr.log" >&2
  if [[ "$build_exit" -ne 0 ]]; then
    conformance_record_native_execution build_failed "$build_exit" -1
    local message="conformance manifest build exited $build_exit for $conformance_expected_suite; no backend leg ran and build evidence is retained in $conformance_native_dir"
    conformance_emit_common failed native_build_failed "$message" "$build_exit" manifest unknown || return 4
    return "$build_exit"
  fi

  printf -v conformance_native_command '%q ' "$native_binary" -suite "$conformance_expected_suite" -summary "$conformance_summary_file"
  conformance_native_command="${conformance_native_command% }"
  printf '%s\n' "$conformance_native_command" > "$conformance_native_dir/native-command.txt"
  conformance_reset_summary || return 4
  set +e
  I18N_SUITE_KIND=conformance I18N_SUITE_SELECTOR="$conformance_expected_suite" \
    "$native_binary" -suite "$conformance_expected_suite" -summary "$conformance_summary_file" \
    > "$conformance_native_dir/native.stdout.log" 2> "$conformance_native_dir/native.stderr.log"
  local native_exit=$?
  set -e
  cat "$conformance_native_dir/native.stdout.log" "$conformance_native_dir/native.stderr.log" >&2
  conformance_record_native_execution completed "$build_exit" "$native_exit"
  if [[ -s "$conformance_native_dir/native.stdout.log" || -s "$conformance_native_dir/native.stderr.log" ]]; then
    chmod 600 "$conformance_native_dir/"*.log "$conformance_native_dir/"*-command.txt
  fi

  if [[ ! -s "$conformance_summary_file" ]]; then
    local missing_exit="$native_exit"
    if [[ "$missing_exit" -eq 0 ]]; then
      missing_exit=4
    fi
    local message="conformance manifest runner exited $native_exit for $conformance_expected_suite without writing a summary; raw output is retained in $conformance_native_dir and no pass is claimed"
    conformance_emit_common failed native_summary_missing "$message" "$missing_exit" manifest unknown || return 4
    return "$missing_exit"
  fi
  cp -- "$conformance_summary_file" "$conformance_native_dir/native-summary.json"
  chmod 600 "$conformance_native_dir/native-summary.json"

  set +e
  go run ./scripts/build/summarycmd validate \
    --expected-kind conformance --expected-suite "$conformance_expected_suite" \
    --file "$conformance_summary_file" --exit-code "$native_exit" \
    > "$conformance_native_dir/validated-summary.json" \
    2> "$conformance_native_dir/validation.stderr.log"
  local validation_exit=$?
  set -e
  if [[ "$validation_exit" -ne 0 ]]; then
    cat "$conformance_native_dir/validation.stderr.log" >&2
    cp -- "$conformance_summary_file" "$conformance_native_dir/invalid-native-summary.json"
    local message="conformance manifest runner produced an invalid identity/status envelope for $conformance_expected_suite (exit $native_exit, validator exit $validation_exit); the raw envelope is retained in $conformance_native_dir"
    conformance_emit_common failed invalid_summary "$message" 4 manifest unknown || return 4
    return 4
  fi
  chmod 600 "$conformance_native_dir/validated-summary.json" "$conformance_native_dir/validation.stderr.log"
  return "$native_exit"
}

conformance_main() {
  if [[ $# -lt 2 ]]; then
    echo "error: usage: conformance_main SUITE {not_implemented|manifest} [wrapper arguments]" >&2
    return 2
  fi
  local suite="$1"
  local mode="$2"
  shift 2
  conformance_invocation_args=("$@")
  if [[ ! "$suite" =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]]; then
    echo "error: invalid conformance wrapper suite identity: $suite" >&2
    return 2
  fi
  conformance_init "$suite" || return $?

  local error_code=""
  local message=""
  if [[ ${#conformance_invocation_args[@]} -ne 0 ]]; then
    error_code=unexpected_arguments
    message="conformance wrapper $suite does not accept positional arguments; received ${#conformance_invocation_args[@]}"
  elif [[ -n "${I18N_SUITE_KIND:-}" && "$I18N_SUITE_KIND" != conformance ]]; then
    error_code=wrong_kind
    message="conformance wrapper $suite expected I18N_SUITE_KIND=conformance, got $I18N_SUITE_KIND"
  elif [[ -n "${I18N_SUITE_SELECTOR:-}" && "$I18N_SUITE_SELECTOR" != "$suite" ]]; then
    error_code=wrong_suite
    message="conformance wrapper $suite expected I18N_SUITE_SELECTOR=$suite, got $I18N_SUITE_SELECTOR"
  elif [[ "$mode" != not_implemented && "$mode" != manifest ]]; then
    error_code=invalid_wrapper_mode
    message="conformance wrapper $suite has invalid mode $mode; expected not_implemented or manifest"
  fi
  if [[ -n "$error_code" ]]; then
    echo "error: $message" >&2
    conformance_emit_common invalid_invocation "$error_code" "$message" 2 "$mode" not_run || return 4
    return 2
  fi

  case "$mode" in
    not_implemented)
      echo "error: $conformance_feature_blocker" >&2
      conformance_emit_common not_implemented suite_not_implemented \
        "$conformance_feature_blocker" 3 not_implemented not_run || return 4
      return 3
      ;;
    manifest)
      conformance_run_manifest
      ;;
  esac
}
