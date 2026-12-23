#!/usr/bin/env bash
# shellcheck shell=bash
# Shared entry-point mechanics for e2e, security, and restore-drill wrappers.
# This file is sourced, not executed. Evidence is never cleaned up.
#
# Placeholder suite files call:
#   verification_main SUITE SCRIPT [ARG ...]
#
# A real feature owner replaces only the suite file, defines
#   verification_real_suite() { ...; }
# and keeps the same verification_main call. verification_init always runs
# first and binds the directory kind, hard-coded suite, script basename,
# dispatcher environment, manifest entry, and arguments. The real function
# must write I18N_SUMMARY_FILE and return the suite's exit status. The common
# finalizer validates that summary's identity and process/status consistency.

verification_common_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
verification_root_dir="$(cd "$verification_common_dir/../.." && pwd)"
verification_kind="$(basename "$verification_common_dir")"

verification_summarycmd() {
  if [[ -n "${I18N_SUMMARYCMD_BINARY:-}" ]]; then
    "$I18N_SUMMARYCMD_BINARY" "$@"
  else
    "${I18N_GO:-go}" run ./scripts/build/summarycmd "$@"
  fi
}

verification_abort() {
  local message="$1"
  echo "error: $message" >&2
  verification_metadata_status=failed
  verification_metadata_exit=4
  verification_finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  verification_blocker="$message"
  verification_write_invocation || true
  exit 4
}

verification_write_invocation() {
  VERIFICATION_OUTPUT_FILE="$verification_invocation_file" \
  VERIFICATION_KIND="$verification_kind" \
  VERIFICATION_SUITE="$verification_suite" \
  VERIFICATION_SCRIPT="$verification_script" \
  VERIFICATION_ROOT_DIR="$verification_root_dir" \
  VERIFICATION_INVOCATION_CWD="$verification_invocation_cwd" \
  VERIFICATION_EVIDENCE_DIR="$verification_evidence_dir" \
  VERIFICATION_ARTIFACT_DIR="$verification_artifact_dir" \
  VERIFICATION_SUMMARY_FILE="$verification_summary_file" \
  VERIFICATION_PLAN_TASKS="$verification_plan_tasks" \
  VERIFICATION_REQUIREMENTS="$verification_requirements" \
  VERIFICATION_AREA="$verification_area" \
  VERIFICATION_NOTE="$verification_note" \
  VERIFICATION_WRAPPER_PID="$$" \
  VERIFICATION_CALLER_KIND="${I18N_SUITE_KIND-}" \
  VERIFICATION_CALLER_KIND_PRESENT="${I18N_SUITE_KIND+x}" \
  VERIFICATION_CALLER_SELECTOR="${I18N_SUITE_SELECTOR-}" \
  VERIFICATION_CALLER_SELECTOR_PRESENT="${I18N_SUITE_SELECTOR+x}" \
  VERIFICATION_CALLER_EVIDENCE="${I18N_EVIDENCE_DIR-}" \
  VERIFICATION_CALLER_EVIDENCE_PRESENT="${I18N_EVIDENCE_DIR+x}" \
  VERIFICATION_CALLER_ARTIFACT="${I18N_ARTIFACT_DIR-}" \
  VERIFICATION_CALLER_ARTIFACT_PRESENT="${I18N_ARTIFACT_DIR+x}" \
  VERIFICATION_EXECUTION_ATTEMPTED="$verification_execution_attempted" \
  VERIFICATION_STATUS="$verification_metadata_status" \
  VERIFICATION_EXIT_CODE="$verification_metadata_exit" \
  VERIFICATION_BLOCKER="$verification_blocker" \
  VERIFICATION_STARTED_AT="$verification_started_at" \
  VERIFICATION_FINISHED_AT="$verification_finished_at" \
    node - "${verification_arguments[@]}" <<'NODE'
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const env = process.env;
const list = (value) => value ? value.split(',').filter(Boolean) : [];
const nullable = (valueName, presentName) =>
  env[presentName] === 'x' ? env[valueName] : null;
const hashFile = (file) => {
  if (!file) return null;
  try {
    const data = fs.readFileSync(file);
    return data.length ? crypto.createHash('sha256').update(data).digest('hex') : null;
  } catch (_) {
    return null;
  }
};
let summaryStatus = null;
try {
  const summary = JSON.parse(fs.readFileSync(env.VERIFICATION_SUMMARY_FILE, 'utf8'));
  summaryStatus = typeof summary.status === 'string' ? summary.status : null;
} catch (_) {}
const metadata = {
  schemaVersion: 'i18n.verification-invocation.v1',
  kind: env.VERIFICATION_KIND,
  suite: env.VERIFICATION_SUITE,
  script: path.relative(env.VERIFICATION_ROOT_DIR, env.VERIFICATION_SCRIPT),
  scriptSha256: hashFile(env.VERIFICATION_SCRIPT),
  planTasks: list(env.VERIFICATION_PLAN_TASKS),
  requirements: list(env.VERIFICATION_REQUIREMENTS),
  area: env.VERIFICATION_AREA,
  note: env.VERIFICATION_NOTE === '-' ? null : env.VERIFICATION_NOTE,
  wrapperPid: Number(env.VERIFICATION_WRAPPER_PID),
  invocationCwd: env.VERIFICATION_INVOCATION_CWD,
  rootDir: env.VERIFICATION_ROOT_DIR,
  evidenceDir: env.VERIFICATION_EVIDENCE_DIR,
  artifactDir: env.VERIFICATION_ARTIFACT_DIR,
  summaryPath: env.VERIFICATION_SUMMARY_FILE,
  summarySha256: hashFile(env.VERIFICATION_SUMMARY_FILE),
  summaryStatus,
  environment: {
    I18N_SUITE_KIND: nullable('VERIFICATION_CALLER_KIND', 'VERIFICATION_CALLER_KIND_PRESENT'),
    I18N_SUITE_SELECTOR: nullable('VERIFICATION_CALLER_SELECTOR', 'VERIFICATION_CALLER_SELECTOR_PRESENT'),
    I18N_EVIDENCE_DIR: nullable('VERIFICATION_CALLER_EVIDENCE', 'VERIFICATION_CALLER_EVIDENCE_PRESENT'),
    I18N_ARTIFACT_DIR: nullable('VERIFICATION_CALLER_ARTIFACT', 'VERIFICATION_CALLER_ARTIFACT_PRESENT'),
  },
  arguments: process.argv.slice(2),
  executionAttempted: env.VERIFICATION_EXECUTION_ATTEMPTED === '1',
  status: env.VERIFICATION_STATUS,
  exitCode: env.VERIFICATION_EXIT_CODE === '' ? null : Number(env.VERIFICATION_EXIT_CODE),
  blocker: env.VERIFICATION_BLOCKER || null,
  startedAt: env.VERIFICATION_STARTED_AT,
  finishedAt: env.VERIFICATION_FINISHED_AT || null,
};
const output = env.VERIFICATION_OUTPUT_FILE;
const temporary = `${output}.tmp-${process.pid}`;
fs.writeFileSync(temporary, JSON.stringify(metadata, null, 2) + '\n', {mode: 0o600});
fs.renameSync(temporary, output);
fs.chmodSync(output, 0o600);
NODE
}

verification_write_result() {
  local status="$1"
  local message="$2"
  VERIFICATION_OUTPUT_FILE="$verification_result_file" \
  VERIFICATION_INVOCATION_FILE="$verification_invocation_file" \
  VERIFICATION_STATUS="$status" \
  VERIFICATION_BLOCKER="$message" \
  VERIFICATION_EXECUTION_ATTEMPTED="$verification_execution_attempted" \
    node - <<'NODE'
const fs = require('fs');
const env = process.env;
const invocation = JSON.parse(fs.readFileSync(env.VERIFICATION_INVOCATION_FILE, 'utf8'));
const result = {
  schemaVersion: 'i18n.verification-entry-point-result.v1',
  kind: invocation.kind,
  suite: invocation.suite,
  implementationStatus: env.VERIFICATION_STATUS,
  executionAttempted: env.VERIFICATION_EXECUTION_ATTEMPTED === '1',
  coverageClaimed: false,
  planTasks: invocation.planTasks,
  requirements: invocation.requirements,
  area: invocation.area,
  note: invocation.note,
  blocker: env.VERIFICATION_BLOCKER,
  invocationMetadata: env.VERIFICATION_INVOCATION_FILE,
};
fs.writeFileSync(env.VERIFICATION_OUTPUT_FILE, JSON.stringify(result, null, 2) + '\n', {mode: 0o600});
fs.chmodSync(env.VERIFICATION_OUTPUT_FILE, 0o600);
NODE
}

# Emit only non-passed entry-point/infrastructure outcomes. Real passing
# evidence is written by verification_real_suite and checked by
# verification_complete_real; this helper never manufactures backend legs.
verification_finish_entry_point() {
  local status="$1"
  local code="$2"
  local message="$3"
  local exit_code="$4"
  local emit_args

  verification_metadata_status="$status"
  verification_metadata_exit="$exit_code"
  verification_finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  verification_blocker="$message"
  verification_write_invocation || verification_abort "could not retain invocation metadata for $verification_kind/$verification_suite"
  verification_write_result "$status" "$message" || verification_abort "could not write entry-point result for $verification_kind/$verification_suite"

  emit_args=(emit --kind "$verification_kind" --suite "$verification_suite"
    --status "$status" --error-code "$code" --error-message "$message"
    --result-file "$verification_result_file")
  if [[ -n "$verification_requirements" ]]; then
    emit_args+=(--requirements "$verification_requirements")
  fi
  if ! verification_summarycmd "${emit_args[@]}" \
    > "$verification_evidence_dir/common-summary.json" \
    2> "$verification_evidence_dir/envelope-emitter.stderr.log"; then
    verification_abort "could not emit $verification_kind/$verification_suite $status envelope"
  fi
  if ! verification_summarycmd validate \
    --file "$verification_evidence_dir/common-summary.json" \
    --exit-code "$exit_code" \
    --expected-kind "$verification_kind" --expected-suite "$verification_suite" \
    > "$verification_evidence_dir/validated-summary.json" \
    2> "$verification_evidence_dir/envelope-validation.stderr.log"; then
    verification_abort "constructed $verification_kind/$verification_suite envelope failed validation"
  fi
  if [[ -L "$verification_summary_file" || ( -e "$verification_summary_file" && ! -f "$verification_summary_file" ) ]]; then
    verification_abort "summary path is not a regular file: $verification_summary_file"
  fi
  if ! cp -- "$verification_evidence_dir/common-summary.json" "$verification_summary_file"; then
    verification_abort "could not publish summary to $verification_summary_file"
  fi
  chmod 600 "$verification_summary_file" \
    "$verification_evidence_dir/common-summary.json" \
    "$verification_evidence_dir/validated-summary.json" \
    "$verification_result_file" "$verification_invocation_file"
  verification_write_invocation || verification_abort "could not finalize invocation metadata for $verification_kind/$verification_suite"
  if [[ "$verification_direct_output" -eq 1 ]]; then
    cat "$verification_evidence_dir/validated-summary.json"
  fi
  exit "$exit_code"
}

verification_complete_real() {
  local real_exit="$1"
  local final_exit="$real_exit"
  local validation_log="$verification_evidence_dir/real-validation.stderr.log"
  local invalid_copy="$verification_evidence_dir/invalid-summary.json"

  if [[ ! -s "$verification_summary_file" ]]; then
    if [[ "$final_exit" -eq 0 ]]; then final_exit=4; fi
    verification_finish_entry_point failed summary_missing \
      "real $verification_kind suite '$verification_suite' exited $real_exit without writing I18N_SUMMARY_FILE; invocation metadata and artifacts are retained in $verification_evidence_dir" \
      "$final_exit"
  fi

  if ! verification_summarycmd validate \
    --file "$verification_summary_file" --exit-code "$real_exit" \
    --expected-kind "$verification_kind" --expected-suite "$verification_suite" \
    > "$verification_evidence_dir/validated-summary.json" 2> "$validation_log"; then
    if ! cp -- "$verification_summary_file" "$invalid_copy"; then
      verification_abort "could not retain invalid real-suite summary from $verification_summary_file"
    fi
    if [[ "$final_exit" -eq 0 ]]; then final_exit=4; fi
    verification_finish_entry_point failed invalid_summary \
      "real $verification_kind suite '$verification_suite' returned an invalid common envelope (process exit $real_exit); original summary is retained at $invalid_copy" \
      "$final_exit"
  fi

  if [[ "$verification_summary_file" != "$verification_evidence_dir/common-summary.json" ]]; then
    if ! cp -- "$verification_summary_file" "$verification_evidence_dir/common-summary.json"; then
      verification_abort "could not retain real-suite summary from $verification_summary_file"
    fi
  fi
  chmod 600 "$verification_summary_file" \
    "$verification_evidence_dir/common-summary.json" \
    "$verification_evidence_dir/validated-summary.json" "$validation_log"
  verification_metadata_status=real_suite_validated
  verification_metadata_exit="$real_exit"
  verification_finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  verification_blocker=""
  verification_write_invocation || verification_abort "could not finalize real-suite invocation metadata for $verification_kind/$verification_suite"
  if [[ "$verification_direct_output" -eq 1 ]]; then
    cat "$verification_evidence_dir/validated-summary.json"
  fi
  exit "$real_exit"
}

verification_init() {
  local suite="${1:-}"
  local script_input="${2:-}"
  local evidence_parent
  local caller_evidence
  local caller_artifact
  local manifest_entry
  local name
  local found=0

  if [[ -z "$suite" || -z "$script_input" ]]; then
    echo "error: verification_init requires SUITE and SCRIPT" >&2
    exit 2
  fi
  if [[ ! "$suite" =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]]; then
    echo "error: invalid hard-coded suite name $suite" >&2
    exit 2
  fi
  case "$verification_kind" in
    e2e|security|restore-drill) ;;
    *) echo "error: unsupported wrapper kind $verification_kind" >&2; exit 2 ;;
  esac
  if [[ -z "${I18N_SUMMARY_FILE:-}" ]]; then
    echo "error: $verification_kind suite '$suite' requires I18N_SUMMARY_FILE" >&2
    exit 2
  fi

  umask 077
  verification_suite="$suite"
  verification_invocation_cwd="$PWD"
  verification_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  verification_finished_at=""
  verification_metadata_status=initialized
  verification_metadata_exit=""
  verification_blocker=""
  verification_execution_attempted=0
  verification_direct_output=1
  verification_arguments=("$@")
  shift 2
  verification_arguments=("$@")

  verification_script="$script_input"
  if [[ "$verification_script" != /* ]]; then
    verification_script="$verification_invocation_cwd/$verification_script"
  fi
  if [[ -d "$(dirname "$verification_script")" ]]; then
    verification_script="$(cd "$(dirname "$verification_script")" && pwd)/$(basename "$verification_script")"
  fi

  cd "$verification_root_dir"
  verification_summary_file="$I18N_SUMMARY_FILE"
  if [[ "$verification_summary_file" != /* ]]; then
    verification_summary_file="$verification_root_dir/$verification_summary_file"
  fi
  if [[ -L "$verification_summary_file" || ( -e "$verification_summary_file" && ! -f "$verification_summary_file" ) ]]; then
    echo "error: summary path is not a regular file: $verification_summary_file" >&2
    exit 2
  fi
  if [[ -s "$verification_summary_file" ]]; then
    echo "error: refusing to overwrite nonempty summary $verification_summary_file; use a fresh path" >&2
    exit 4
  fi
  mkdir -p "$(dirname "$verification_summary_file")"

  caller_evidence="${I18N_EVIDENCE_DIR:-}"
  caller_artifact="${I18N_ARTIFACT_DIR:-}"
  evidence_parent="${caller_evidence:-$verification_root_dir/.tmp/verification-evidence}"
  if [[ "$evidence_parent" != /* ]]; then
    evidence_parent="$verification_root_dir/$evidence_parent"
  fi
  if [[ -L "$evidence_parent" || ( -e "$evidence_parent" && ! -d "$evidence_parent" ) ]]; then
    echo "error: evidence parent is not a real directory: $evidence_parent" >&2
    exit 2
  fi
  if [[ ! -d "$evidence_parent" ]]; then
    mkdir -p "$evidence_parent"
    chmod 700 "$evidence_parent"
  fi
  verification_evidence_dir="$(mktemp -d "$evidence_parent/$verification_kind.$verification_suite.wrapper.XXXXXXXX")"
  chmod 700 "$verification_evidence_dir"
  verification_invocation_file="$verification_evidence_dir/invocation.json"
  verification_result_file="$verification_evidence_dir/entry-point-result.json"

  if [[ -n "$caller_artifact" ]]; then
    verification_artifact_dir="$caller_artifact"
    if [[ "$verification_artifact_dir" != /* ]]; then
      verification_artifact_dir="$verification_root_dir/$verification_artifact_dir"
    fi
    if [[ -L "$verification_artifact_dir" || ( -e "$verification_artifact_dir" && ! -d "$verification_artifact_dir" ) ]]; then
      verification_abort "artifact path is not a real directory: $verification_artifact_dir"
    fi
    if [[ ! -d "$verification_artifact_dir" ]]; then
      mkdir -p "$verification_artifact_dir"
      chmod 700 "$verification_artifact_dir"
    fi
  else
    verification_artifact_dir="$verification_evidence_dir/artifacts"
    mkdir -p "$verification_artifact_dir"
    chmod 700 "$verification_artifact_dir"
  fi

  if [[ -n "$caller_evidence" && -n "$caller_artifact" ]]; then
    local normalized_caller_evidence="$caller_evidence"
    if [[ "$normalized_caller_evidence" != /* ]]; then
      normalized_caller_evidence="$verification_root_dir/$normalized_caller_evidence"
    fi
    if [[ "$verification_summary_file" == "$normalized_caller_evidence/raw-summary.json" && \
      "$verification_artifact_dir" == "$normalized_caller_evidence/artifacts" ]]; then
      verification_direct_output=0
    fi
  fi

  verification_plan_tasks=""
  verification_requirements=""
  verification_area=""
  verification_note="-"
  while IFS=$'\t' read -r name verification_plan_tasks verification_requirements verification_area verification_note manifest_entry; do
    if [[ "$name" == "$verification_suite" ]]; then
      found=1
      break
    fi
  done < "$verification_common_dir/suites.tsv"
  if [[ "$found" -ne 1 ]]; then
    verification_plan_tasks=""
    verification_requirements=""
    verification_area=""
    verification_note="-"
  fi

  verification_write_invocation || verification_abort "could not initialize invocation metadata for $verification_kind/$verification_suite"

  if [[ "$(basename "$verification_script")" != "$verification_suite.sh" ]]; then
    verification_finish_entry_point invalid_invocation wrong_script \
      "wrapper script $(basename "$verification_script") does not match hard-coded suite $verification_suite; expected $verification_suite.sh" 2
  fi
  if [[ "$found" -ne 1 ]]; then
    verification_finish_entry_point invalid_invocation unknown_suite \
      "$verification_kind suite '$verification_suite' has no entry in $verification_common_dir/suites.tsv" 2
  fi
  if [[ "${I18N_SUITE_KIND-}" != "$verification_kind" ]]; then
    verification_finish_entry_point invalid_invocation wrong_kind \
      "expected I18N_SUITE_KIND=$verification_kind, got ${I18N_SUITE_KIND-<unset>}" 2
  fi
  if [[ "${I18N_SUITE_SELECTOR-}" != "$verification_suite" ]]; then
    verification_finish_entry_point invalid_invocation wrong_suite \
      "expected I18N_SUITE_SELECTOR=$verification_suite, got ${I18N_SUITE_SELECTOR-<unset>}" 2
  fi
  if [[ "${#verification_arguments[@]}" -ne 0 ]]; then
    verification_finish_entry_point invalid_invocation unexpected_arguments \
      "$verification_kind suite '$verification_suite' accepts no wrapper arguments; got ${#verification_arguments[@]}" 2
  fi

  printf 'wrapper evidence directory: %s\nwrapper invocation metadata: %s\n' \
    "$verification_evidence_dir" "$verification_invocation_file" >&2
}

verification_not_implemented() {
  local relative_path="scripts/$verification_kind/$verification_suite.sh"
  local message
  case "$verification_kind" in
    e2e)
      message="e2e suite '$verification_suite' is not implemented; $verification_plan_tasks ($verification_area) must provide the real public-contract SPA/CLI workflow in $relative_path; no suite execution or backend leg is claimed"
      ;;
    security)
      message="security suite '$verification_suite' is not implemented; $verification_plan_tasks ($verification_area) must provide the real authentication, authorization, or abuse-resistance suite in $relative_path; no suite execution or backend leg is claimed"
      ;;
    restore-drill)
      message="restore drill '$verification_suite' is not implemented; $verification_plan_tasks ($verification_area) must provide fresh-node backup restoration and content/revision verification in $relative_path; no backup, restore, fresh-node verification, or backend leg is claimed"
      ;;
  esac
  if [[ "$verification_note" != "-" ]]; then
    message="$message; $verification_note"
  fi
  verification_finish_entry_point not_implemented suite_not_implemented "$message" 3
}

verification_main() {
  local suite="${1:-}"
  local script="${2:-}"
  local real_exit
  shift 2
  verification_init "$suite" "$script" "$@"
  if declare -F verification_real_suite > /dev/null; then
    verification_execution_attempted=1
    set +e
    verification_real_suite "$@"
    real_exit=$?
    set -e
    verification_complete_real "$real_exit"
  fi
  verification_not_implemented
}
