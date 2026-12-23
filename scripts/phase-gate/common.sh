#!/usr/bin/env bash
# Shared mechanics for verification-gate entry points.  This file is sourced,
# not executed.  Evidence is fresh, private, retained, and run-identified.

# shellcheck shell=bash

gate_root_dir=""
gate_kind=""
gate_suite=""
gate_summary_file=""
gate_evidence_dir=""
gate_artifact_dir=""
gate_evidence_parent=""
gate_run_id=""
gate_direct_output=0
gate_actual_exit=0

gate_prepare_directories() {
  mkdir -p "$gate_evidence_dir" "$gate_artifact_dir" \
    "$gate_evidence_dir/logs" "$gate_evidence_dir/suites"
  chmod 700 "$gate_evidence_dir" "$gate_artifact_dir" \
    "$gate_evidence_dir/logs" "$gate_evidence_dir/suites"
}

gate_write_run_identity() {
  local identity_file="$gate_evidence_dir/run-identity.json"
  GATE_IDENTITY_FILE="$identity_file" GATE_RUN_ID="$gate_run_id" \
  GATE_IDENTITY_KIND="$gate_kind" GATE_IDENTITY_SUITE="$gate_suite" \
  GATE_IDENTITY_EVIDENCE_DIR="$gate_evidence_dir" \
  GATE_IDENTITY_EVIDENCE_PARENT="$gate_evidence_parent" \
  GATE_IDENTITY_SUMMARY_FILE="$gate_summary_file" \
  GATE_IDENTITY_CALLER_EVIDENCE="${I18N_EVIDENCE_DIR:-}" \
  GATE_IDENTITY_CALLER_ARTIFACT="${I18N_ARTIFACT_DIR:-}" \
    node <<'NODE'
const fs = require('fs');
const identity = {
  schemaVersion: 'i18n.verification-run-identity.v1',
  runId: process.env.GATE_RUN_ID,
  kind: process.env.GATE_IDENTITY_KIND,
  suite: process.env.GATE_IDENTITY_SUITE,
  createdAt: new Date().toISOString(),
  fresh: true,
  evidenceDir: process.env.GATE_IDENTITY_EVIDENCE_DIR,
  evidenceParent: process.env.GATE_IDENTITY_EVIDENCE_PARENT,
  summaryPath: process.env.GATE_IDENTITY_SUMMARY_FILE,
  callerEvidenceDir: process.env.GATE_IDENTITY_CALLER_EVIDENCE || null,
  callerArtifactDir: process.env.GATE_IDENTITY_CALLER_ARTIFACT || null,
};
fs.writeFileSync(process.env.GATE_IDENTITY_FILE, JSON.stringify(identity, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$identity_file"
}

gate_init_error() {
  local code="$1"
  local message="$2"
  local exit_code="$3"
  local error_parent="$gate_root_dir/.tmp/verification-evidence"
  echo "error: $message" >&2
  mkdir -p "$error_parent"
  chmod 700 "$error_parent"
  gate_evidence_parent="$error_parent"
  gate_evidence_dir="$(mktemp -d "$error_parent/${gate_kind}.${gate_suite}.error.XXXXXXXX")"
  gate_artifact_dir="$gate_evidence_dir/artifacts"
  gate_prepare_directories
  gate_summary_file="$gate_evidence_dir/raw-summary.json"
  gate_direct_output=1
  gate_run_id="$(basename "$gate_evidence_dir")-$(date -u +%s%N)-$$"
  gate_write_run_identity
  gate_write_envelope failed "$code" "$message" "$exit_code" "" "" ""
  exit "$gate_actual_exit"
}

gate_init() {
  local expected_kind="$1"
  local expected_suite="$2"
  local caller_evidence="${I18N_EVIDENCE_DIR:-}"
  local caller_artifact="${I18N_ARTIFACT_DIR:-}"
  local summary_parent
  local entry

  gate_root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
  cd "$gate_root_dir"
  umask 077
  gate_kind="$expected_kind"
  gate_suite="$expected_suite"
  gate_direct_output=0
  gate_actual_exit=0

  if [[ "$caller_evidence" != /* && -n "$caller_evidence" ]]; then
    caller_evidence="$gate_root_dir/$caller_evidence"
  fi
  if [[ "$caller_artifact" != /* && -n "$caller_artifact" ]]; then
    caller_artifact="$gate_root_dir/$caller_artifact"
  fi
  if [[ -n "$caller_artifact" && -z "$caller_evidence" ]]; then
    gate_init_error invalid_invocation "I18N_ARTIFACT_DIR requires I18N_EVIDENCE_DIR so a fresh run identity can be established" 2
  fi
  if [[ -n "$caller_evidence" && ( -L "$caller_evidence" || ( -e "$caller_evidence" && ! -d "$caller_evidence" ) ) ]]; then
    gate_init_error invalid_invocation "evidence path is not a real directory: $caller_evidence" 2
  fi
  if [[ -n "$caller_artifact" && ( -L "$caller_artifact" || ( -e "$caller_artifact" && ! -d "$caller_artifact" ) ) ]]; then
    gate_init_error invalid_invocation "artifact path is not a real directory: $caller_artifact" 2
  fi

  if [[ -n "$caller_evidence" && -n "$caller_artifact" ]]; then
    # run-suite.sh creates this exact directory immediately before invocation.
    # Accept it only while it is still demonstrably fresh.  Never reuse a
    # caller-selected directory containing old summaries or artifacts.
    if [[ ! -d "$caller_evidence" || ! -d "$caller_artifact" ]]; then
      gate_init_error invalid_invocation "dispatcher evidence and artifact directories must already exist: $caller_evidence" 2
    fi
    for entry in "$caller_evidence"/* "$caller_evidence"/.[!.]* "$caller_evidence"/..?*; do
      [[ -e "$entry" || -L "$entry" ]] || continue
      case "${entry##*/}" in
        raw-summary.json|artifacts|suite.stdout.log|suite.stderr.log) ;;
        *) gate_init_error stale_evidence_dir "refusing nonempty caller-selected evidence directory $caller_evidence; unexpected entry ${entry##*/}" 4 ;;
      esac
    done
    if [[ -s "$caller_evidence/suite.stdout.log" || -s "$caller_evidence/suite.stderr.log" ]]; then
      gate_init_error stale_evidence_dir "refusing to reuse nonempty dispatcher logs in $caller_evidence" 4
    fi
    if [[ -L "$caller_evidence/raw-summary.json" || ( -e "$caller_evidence/raw-summary.json" && ! -f "$caller_evidence/raw-summary.json" ) || -s "$caller_evidence/raw-summary.json" ]]; then
      gate_init_error stale_evidence_dir "refusing to reuse nonempty or unsafe dispatcher summary $caller_evidence/raw-summary.json" 4
    fi
    if [[ -d "$caller_artifact" ]]; then
      for entry in "$caller_artifact"/* "$caller_artifact"/.[!.]* "$caller_artifact"/..?*; do
        [[ -e "$entry" || -L "$entry" ]] || continue
        gate_init_error stale_evidence_dir "refusing nonempty caller-selected artifact directory $caller_artifact; unexpected entry ${entry##*/}" 4
      done
    fi
    gate_evidence_parent="$caller_evidence"
    gate_evidence_dir="$caller_evidence"
    gate_artifact_dir="$caller_artifact"
  else
    gate_evidence_parent="${caller_evidence:-$gate_root_dir/.tmp/verification-evidence}"
    mkdir -p "$gate_evidence_parent"
    chmod 700 "$gate_evidence_parent"
    # A caller-provided path without the dispatcher artifact contract is a
    # parent, never an evidence directory to reuse.
    gate_evidence_dir="$(mktemp -d "$gate_evidence_parent/${expected_kind}.${expected_suite}.run.XXXXXXXX")"
    gate_artifact_dir="$gate_evidence_dir/artifacts"
  fi
  gate_prepare_directories

  if [[ -n "${I18N_SUMMARY_FILE:-}" ]]; then
    gate_summary_file="$I18N_SUMMARY_FILE"
  elif [[ -n "$caller_evidence" && -n "$caller_artifact" ]]; then
    gate_summary_file="$caller_evidence/raw-summary.json"
  else
    gate_summary_file="$gate_evidence_dir/raw-summary.json"
    gate_direct_output=1
  fi
  if [[ "$gate_summary_file" != /* ]]; then
    gate_summary_file="$gate_root_dir/$gate_summary_file"
  fi
  if [[ -L "$gate_summary_file" || ( -e "$gate_summary_file" && ! -f "$gate_summary_file" ) ]]; then
    gate_init_error invalid_invocation "summary path is not a regular file: $gate_summary_file" 2
  fi
  if [[ -s "$gate_summary_file" ]]; then
    gate_init_error stale_evidence_dir "refusing to overwrite a caller-selected nonempty summary $gate_summary_file; use a fresh path" 4
  fi
  summary_parent="$(dirname "$gate_summary_file")"
  if [[ ! -d "$summary_parent" ]]; then
    mkdir -p "$summary_parent"
    chmod 700 "$summary_parent"
  fi

  gate_run_id="$(basename "$gate_evidence_dir")-$(date -u +%s%N)-$$"
  export GATE_RUN_ID="$gate_run_id"
  export GATE_EVIDENCE_RUN_DIR="$gate_evidence_dir"
  gate_write_run_identity
  : > "$gate_summary_file"
  chmod 600 "$gate_summary_file"

  if [[ -n "${I18N_SUITE_KIND:-}" && "$I18N_SUITE_KIND" != "$expected_kind" ]]; then
    gate_write_envelope invalid_invocation wrong_kind \
      "expected I18N_SUITE_KIND=$expected_kind, got $I18N_SUITE_KIND" 2 "" "" ""
    exit "$gate_actual_exit"
  fi
  if [[ -n "${I18N_SUITE_SELECTOR:-}" && "$I18N_SUITE_SELECTOR" != "$expected_suite" ]]; then
    gate_write_envelope invalid_invocation wrong_suite \
      "expected I18N_SUITE_SELECTOR=$expected_suite, got $I18N_SUITE_SELECTOR" 2 "" "" ""
    exit "$gate_actual_exit"
  fi

  printf 'evidence directory: %s\n' "$gate_evidence_dir" >&2
  printf 'evidence manifest: %s\n' "$gate_evidence_dir/${expected_kind}-evidence-manifest.json" >&2
  printf 'run identity: %s\n' "$gate_run_id" >&2
}

# Write an envelope through summarycmd emit, add only explicitly supplied
# backend evidence, and validate final identity/outcome with summarycmd validate.
gate_write_envelope() {
  local status="$1"
  local code="$2"
  local message="$3"
  local requested_exit="$4"
  local result_file="${5:-}"
  local backends_file="${6:-}"
  local requirements="${7:-}"
  local base_file="$gate_evidence_dir/.envelope-base.json"
  local invalid_file="$gate_evidence_dir/invalid-summary.json"
  local validated_file="$gate_evidence_dir/validated-summary.json"
  local validation_log="$gate_evidence_dir/logs/envelope-validation.stderr.log"
  local emit_args
  local validation_exit
  local fallback_exit

  emit_args=(emit --kind "$gate_kind" --suite "$gate_suite" --status failed
    --error-code envelope_assembly --error-message "temporary envelope assembly state")
  if [[ -n "$result_file" ]]; then
    emit_args+=(--result-file "$result_file")
  fi
  if [[ -n "$requirements" ]]; then
    emit_args+=(--requirements "$requirements")
  fi
  if ! go run ./scripts/build/summarycmd "${emit_args[@]}" > "$base_file" 2> "$gate_evidence_dir/logs/envelope-emit.stderr.log"; then
    echo "error: could not assemble $gate_kind/$gate_suite envelope" >&2
    gate_actual_exit=4
    return 4
  fi

  GATE_FINAL_STATUS="$status" GATE_FINAL_CODE="$code" GATE_FINAL_MESSAGE="$message" \
    node - "$base_file" "$gate_summary_file" "$backends_file" <<'NODE'
const fs = require('fs');
const [basePath, outputPath, backendsPath] = process.argv.slice(2);
const envelope = JSON.parse(fs.readFileSync(basePath, 'utf8'));
envelope.status = process.env.GATE_FINAL_STATUS;
if (envelope.status === 'passed') delete envelope.error;
else envelope.error = {code: process.env.GATE_FINAL_CODE, message: process.env.GATE_FINAL_MESSAGE};
if (backendsPath) {
  const supplied = JSON.parse(fs.readFileSync(backendsPath, 'utf8'));
  if (!Array.isArray(supplied)) throw new Error('backend evidence must be an array');
  envelope.backends = supplied;
} else envelope.backends = [];
fs.writeFileSync(outputPath, JSON.stringify(envelope) + '\n', {mode: 0o600});
NODE
  chmod 600 "$base_file" "$gate_summary_file"

  set +e
  go run ./scripts/build/summarycmd validate \
    --file "$gate_summary_file" --exit-code "$requested_exit" \
    --expected-kind "$gate_kind" --expected-suite "$gate_suite" \
    > "$validated_file" 2> "$validation_log"
  validation_exit=$?
  set -e
  chmod 600 "$validated_file" "$validation_log"
  if [[ "$validation_exit" -ne 0 ]]; then
    cp -- "$gate_summary_file" "$invalid_file"
    chmod 600 "$invalid_file"
    cat "$validation_log" >&2
    fallback_exit="$requested_exit"
    if [[ "$fallback_exit" -eq 0 ]]; then fallback_exit=4; fi
    if ! go run ./scripts/build/summarycmd emit \
      --kind "$gate_kind" --suite "$gate_suite" --status failed \
      --error-code invalid_summary \
      --error-message "the assembled envelope failed identity or passed-evidence validation; see $invalid_file" \
      > "$gate_summary_file" 2>> "$validation_log"; then
      echo "error: could not emit fallback failure envelope" >&2
      gate_actual_exit=4
      return 4
    fi
    chmod 600 "$gate_summary_file"
    set +e
    go run ./scripts/build/summarycmd validate \
      --file "$gate_summary_file" --exit-code "$fallback_exit" \
      --expected-kind "$gate_kind" --expected-suite "$gate_suite" \
      > "$validated_file" 2>> "$validation_log"
    validation_exit=$?
    set -e
    chmod 600 "$gate_summary_file" "$validated_file" "$validation_log"
    if [[ "$validation_exit" -ne 0 ]]; then
      echo "error: fallback envelope is invalid; raw files retained in $gate_evidence_dir" >&2
      gate_actual_exit=4
      return 4
    fi
    gate_actual_exit="$fallback_exit"
  else
    gate_actual_exit="$requested_exit"
  fi

  chmod 600 "$gate_summary_file" "$validated_file"
  GATE_IDENTITY_FILE="$gate_evidence_dir/run-identity.json" \
  GATE_FINAL_SUMMARY_FILE="$gate_summary_file" GATE_FINAL_VALIDATED_FILE="$validated_file" \
  GATE_FINAL_STATUS="$status" GATE_FINAL_EXIT="$gate_actual_exit" \
    node <<'NODE'
const fs = require('fs');
const crypto = require('crypto');
const file = process.env.GATE_IDENTITY_FILE;
const identity = JSON.parse(fs.readFileSync(file, 'utf8'));
const hash = (path) => crypto.createHash('sha256').update(fs.readFileSync(path)).digest('hex');
identity.summarySha256 = hash(process.env.GATE_FINAL_SUMMARY_FILE);
identity.validatedSummarySha256 = hash(process.env.GATE_FINAL_VALIDATED_FILE);
identity.envelopeStatus = process.env.GATE_FINAL_STATUS;
identity.exitCode = Number(process.env.GATE_FINAL_EXIT);
identity.finishedAt = new Date().toISOString();
fs.writeFileSync(file, JSON.stringify(identity, null, 2) + '\n', {mode: 0o600});
NODE
  chmod 600 "$gate_evidence_dir/run-identity.json"
  if [[ "$gate_direct_output" -eq 1 ]]; then cat "$gate_summary_file"; fi
  return 0
}

gate_finish() {
  local status="$1"
  local code="$2"
  local message="$3"
  local requested_exit="$4"
  local result_file="${5:-}"
  local backends_file="${6:-}"
  local requirements="${7:-}"
  gate_write_envelope "$status" "$code" "$message" "$requested_exit" \
    "$result_file" "$backends_file" "$requirements" || true
  exit "$gate_actual_exit"
}
