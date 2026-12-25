#!/usr/bin/env bash
set -euo pipefail

# scripts/phase-gate/7.sh — Phase 7 exit gate (standalone, pure bash + go).
#
# Invoked by the verification dispatcher:
#   make phase-gate PHASE=7
#     -> scripts/build/run-suite.sh phase-gate 7
#       -> scripts/phase-gate/7.sh   (this file)
#
# Phase 7 exit gate (docs/implementation-plan.md, "Phase 7 exit gate"):
# tamper-evident audit storage completes (checkpoints, verified-prefix
# compaction, key rotation — P7-003); scoped audit reading is exposed
# (P7-004); tiered retention, idempotency expiry, and compaction jobs work
# (P7-005); and authorized account recovery with session administration is
# complete (P7-008), every public mutation behind the shared API-008 ULID
# idempotency primitive with replay/409/410 and secret-replay redaction.
# Client administration surfaces (P7-001/P7-002/P7-007), cascading deletion
# workflows (P7-006), and the audit-at-scale benchmark (P7-009) are tracked
# separately in the PR body; this gate runs the implemented Phase 7 suites.
#
# This script is deliberately standalone: it does NOT source
# scripts/phase-gate/common.sh or scripts/conformance/common.sh (both require
# node, which is not available in this environment). All suites run
# SEQUENTIALLY so PostgreSQL connections are never exhausted, and the direct
# go test invocation uses -p 1.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

if [[ -n "${GOROOT:-}" && -d "$GOROOT/bin" ]]; then
  PATH="$GOROOT/bin:$PATH"
fi
if [[ -n "${GOPATH:-}" && -d "$GOPATH/bin" ]]; then
  PATH="$GOPATH/bin:$PATH"
fi
export PATH

kind="${I18N_SUITE_KIND:-phase-gate}"
selector="${I18N_SUITE_SELECTOR:-7}"
summary_file="${I18N_SUMMARY_FILE:-}"
evidence_dir="${I18N_EVIDENCE_DIR:-}"

requirements="API-001,API-008,AUTH-003,AUTH-004,AUTH-010,CLT-003,CLT-004,DOM-003,DOM-004,DOM-005,DOM-006,DOM-010,DOM-011,OPS-004,OPS-005,RT-002,SEC-001,SEC-002,SEC-003,TR-007"

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

json_quote() {
  local value="$1"
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  value=${value//$'\b'/\\b}
  value=${value//$'\f'/\\f}
  value=${value//$'\n'/\\n}
  value=${value//$'\r'/\\r}
  value=${value//$'\t'/\\t}
  printf '"%s"' "$value"
}

requirements_json_array() {
  local IFS=','
  local ids=($requirements)
  local out="" id
  for id in "${ids[@]}"; do
    if [[ -n "$out" ]]; then out+=","; fi
    out+="$(json_quote "$id")"
  done
  printf '[%s]' "$out"
}

extract_backend_status() {
  local file="$1" backend="$2"
  local match
  match="$(grep -o "\"backend\":\"$backend\",\"status\":\"[a-z_]*\"" "$file" 2>/dev/null | head -1 || true)"
  if [[ -n "$match" ]]; then
    printf '%s' "$match" | sed -E 's/.*"status":"([a-z_]+)".*/\1/'
  fi
}

if [[ -z "$evidence_dir" ]]; then
  mkdir -p "$root_dir/.tmp"
  evidence_dir="$(mktemp -d "$root_dir/.tmp/phase-gate-7.XXXXXXXX")"
  chmod 700 "$evidence_dir"
fi
result_file="$evidence_dir/phase-gate-7-result.json"

summary_written=0
suite_entries=()
sqlite_leg_entries=()
postgres_leg_entries=()
failed_suites=()
leg_problems=()

write_result_file() {
  local finished_at="$1"
  local result_status="passed"
  if [[ "${#failed_suites[@]}" -gt 0 || "${#leg_problems[@]}" -gt 0 ]]; then
    result_status="failed"
  fi
  local joined="" entry
  for entry in "${suite_entries[@]}"; do
    if [[ -n "$joined" ]]; then joined+=","; fi
    joined+="$entry"
  done
  local failed_json="" name
  for name in "${failed_suites[@]}" "${leg_problems[@]}"; do
    if [[ -n "$failed_json" ]]; then failed_json+=","; fi
    failed_json+="$(json_quote "$name")"
  done
  printf '{"schemaVersion":"i18n.phase-gate-result.v1","phase":7,"status":%s,"startedAt":%s,"finishedAt":%s,"suites":[%s],"failedSuites":[%s]}\n' \
    "$(json_quote "$result_status")" "$(json_quote "$started_at")" \
    "$(json_quote "$finished_at")" "$joined" "$failed_json" > "$result_file"
  chmod 600 "$result_file" 2>/dev/null || true
}

emit_failed_envelope() {
  local code="$1" message="$2" exit_code="$3"
  local finished_at
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  write_result_file "$finished_at"
  local emit_args=(emit --kind phase-gate --suite 7 --status failed
    --error-code "$code" --error-message "$message"
    --requirements "$requirements")
  if [[ -f "$result_file" ]]; then
    emit_args+=(--result-file "$result_file")
  fi
  set +e
  go run ./scripts/build/summarycmd "${emit_args[@]}" > "$summary_file"
  local emit_exit=$?
  set -e
  if [[ "$emit_exit" -ne 0 || ! -s "$summary_file" ]]; then
    printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"7","status":"failed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[],"error":{"code":%s,"message":%s}}\n' \
      "$(json_quote "$started_at")" "$(json_quote "$finished_at")" \
      "$(requirements_json_array)" "$(json_quote "$code")" \
      "$(json_quote "$message")" > "$summary_file"
  fi
  chmod 600 "$summary_file" 2>/dev/null || true
  summary_written=1
  printf 'phase-gate 7: FAILED [%s] %s\n' "$code" "$message" >&2
  exit "$exit_code"
}

build_leg_json() {
  local backend="$1"
  shift
  local entries=("$@")
  local joined="" entry
  for entry in "${entries[@]}"; do
    if [[ -n "$joined" ]]; then joined+=","; fi
    joined+="$entry"
  done
  printf '{"backend":%s,"status":"passed","result":{"real_backend":true,"suites":[%s],"passedCount":%d,"totalCount":%d}}' \
    "$(json_quote "$backend")" "$joined" "${#entries[@]}" "${#entries[@]}"
}

emit_passed_envelope() {
  local finished_at="$1"
  local envelope
  envelope="$(printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"7","status":"passed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[%s,%s],"result":%s}' \
    "$(json_quote "$started_at")" "$(json_quote "$finished_at")" \
    "$(requirements_json_array)" \
    "$(build_leg_json sqlite "${sqlite_leg_entries[@]}")" \
    "$(build_leg_json postgres "${postgres_leg_entries[@]}")" \
    "$(cat "$result_file")")"
  printf '%s\n' "$envelope" > "$summary_file"
  chmod 600 "$summary_file" 2>/dev/null || true
  set +e
  go run ./scripts/build/summarycmd validate \
    --file "$summary_file" --exit-code 0 \
    --expected-kind phase-gate --expected-suite 7 \
    > "$evidence_dir/self-validation.json" 2> "$evidence_dir/self-validation.stderr.log"
  local validate_exit=$?
  set -e
  if [[ "$validate_exit" -ne 0 ]]; then
    cat "$evidence_dir/self-validation.stderr.log" >&2
    emit_failed_envelope invalid_summary \
      "phase gate 7 internal error: assembled passed envelope failed dispatcher validation" 4
  fi
  summary_written=1
  printf 'phase-gate 7: PASSED (all suites passed on both backends)\n' >&2
  exit 0
}

on_exit() {
  local exit_code=$?
  trap - EXIT
  if [[ "$summary_written" != "1" && -n "$summary_file" ]]; then
    set +e
    go run ./scripts/build/summarycmd emit \
      --kind phase-gate --suite 7 --status failed \
      --error-code phase_gate_incomplete \
      --error-message "phase gate 7 exited $exit_code without writing its summary envelope" \
      --requirements "$requirements" > "$summary_file" 2>/dev/null
    set -e
  fi
  exit "$exit_code"
}
trap on_exit EXIT

record_suite() {
  local name="$1" suite_kind="$2" status="$3" exit_code="$4" evidence_path="$5"
  local sqlite_status="$6" postgres_status="$7"
  suite_entries+=("$(printf '{"name":%s,"kind":%s,"status":%s,"exitCode":%d,"evidence":%s}' \
    "$(json_quote "$name")" "$(json_quote "$suite_kind")" \
    "$(json_quote "$status")" "$exit_code" "$(json_quote "$evidence_path")")")
  if [[ "$suite_kind" != "direct" ]]; then
    local leg_sqlite="${sqlite_status:-missing}"
    local leg_postgres="${postgres_status:-missing}"
    sqlite_leg_entries+=("$(printf '{"name":%s,"kind":%s,"status":%s}' \
      "$(json_quote "$name")" "$(json_quote "$suite_kind")" "$(json_quote "$leg_sqlite")")")
    postgres_leg_entries+=("$(printf '{"name":%s,"kind":%s,"status":%s}' \
      "$(json_quote "$name")" "$(json_quote "$suite_kind")" "$(json_quote "$leg_postgres")")")
    if [[ "$status" == "passed" && ( "$leg_sqlite" != "passed" || "$leg_postgres" != "passed" ) ]]; then
      leg_problems+=("$name(sqlite=$leg_sqlite,postgres=$leg_postgres)")
    fi
  fi
  if [[ "$status" != "passed" ]]; then
    failed_suites+=("$name")
  fi
}

run_wrapper_suite() {
  local name="$1" expected_kind="$2" script="$3" record_name="${4:-$1}"
  local suite_dir="$evidence_dir/suites/$record_name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  local suite_summary="$suite_dir/summary.json"
  local suite_log="$suite_dir/output.log"

  if [[ ! -f "$root_dir/$script" ]]; then
    printf 'phase-gate 7: suite %s MISSING script %s\n' "$record_name" "$script" >&2
    record_suite "$record_name" "$expected_kind" "failed" 3 "$root_dir/$script" "" ""
    return 0
  fi

  printf 'phase-gate 7: running %s suite %s\n' "$expected_kind" "$record_name" >&2
  local exit_code=0
  set +e
  if [[ "$expected_kind" == "benchmark" ]]; then
    env -u I18N_SUITE_KIND -u I18N_CONFORMANCE_SUITE -u I18N_CONFORMANCE_SUMMARY_FILE \
      I18N_SUITE_SELECTOR="$name" \
      I18N_SUMMARY_FILE="$suite_summary" \
      I18N_EVIDENCE_DIR="$suite_dir/evidence" \
      bash "$root_dir/$script" > "$suite_log" 2>&1
  else
    env -u I18N_SUMMARY_FILE -u I18N_SUITE_KIND -u I18N_SUITE_SELECTOR \
      I18N_CONFORMANCE_SUITE="$name" \
      I18N_CONFORMANCE_SUMMARY_FILE="$suite_summary" \
      bash "$root_dir/$script" > "$suite_log" 2>&1
  fi
  exit_code=$?
  set -e

  local validation_exit=-1
  if [[ -s "$suite_summary" ]]; then
    set +e
    go run ./scripts/build/summarycmd validate \
      --file "$suite_summary" --exit-code "$exit_code" \
      --expected-kind "$expected_kind" --expected-suite "$name" \
      > "$suite_dir/validated-summary.json" 2> "$suite_dir/validate.stderr.log"
    validation_exit=$?
    set -e
  fi

  local status="failed"
  if [[ "$exit_code" -eq 0 && "$validation_exit" -eq 0 ]]; then
    status="passed"
  fi
  local sqlite_status="" postgres_status=""
  if [[ -s "$suite_dir/validated-summary.json" ]]; then
    sqlite_status="$(extract_backend_status "$suite_dir/validated-summary.json" sqlite)"
    postgres_status="$(extract_backend_status "$suite_dir/validated-summary.json" postgres)"
  fi
  chmod 600 "$suite_log" "$suite_summary" "$suite_dir/validated-summary.json" "$suite_dir/validate.stderr.log" 2>/dev/null || true
  record_suite "$record_name" "$expected_kind" "$status" "$exit_code" "$suite_summary" "$sqlite_status" "$postgres_status"
  printf 'phase-gate 7: suite %s exit=%d validation=%d status=%s (sqlite=%s postgres=%s)\n' \
    "$record_name" "$exit_code" "$validation_exit" "$status" \
    "${sqlite_status:-none}" "${postgres_status:-none}" >&2
}

run_go_test_suite() {
  local name="go-test-internal"
  local suite_dir="$evidence_dir/suites/$name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  local suite_log="$suite_dir/output.log"
  printf 'phase-gate 7: running pure Go test suites (retention, audit, identity)\n' >&2
  local exit_code=0
  set +e
  go test -count=1 -p 1 \
    ./internal/retention/... \
    ./internal/audit/... \
    ./internal/identity/... > "$suite_log" 2>&1
  exit_code=$?
  set -e
  local status="failed"
  if [[ "$exit_code" -eq 0 ]]; then
    status="passed"
  fi
  chmod 600 "$suite_log" 2>/dev/null || true
  record_suite "$name" "direct" "$status" "$exit_code" "$suite_log" "" ""
  printf 'phase-gate 7: suite %s exit=%d status=%s\n' "$name" "$exit_code" "$status" >&2
}

main() {
  if [[ -z "$summary_file" ]]; then
    echo "error: I18N_SUMMARY_FILE is required; run via: make phase-gate PHASE=7" >&2
    exit 2
  fi
  if [[ "$kind" != "phase-gate" || "$selector" != "7" ]]; then
    emit_failed_envelope invalid_invocation \
      "phase gate 7 expected I18N_SUITE_KIND=phase-gate and I18N_SUITE_SELECTOR=7, got kind=$kind selector=$selector" 2
  fi

  if [[ -z "${I18N_CONFORMANCE_POSTGRES_DSN:-${I18N_POSTGRES_DSN:-${I18N_POSTGRES_URL:-${POSTGRES_DSN:-}}}}" ]]; then
    emit_failed_envelope postgres_dsn_required \
      "phase gate 7 requires a PostgreSQL DSN for the dual-backend legs; set I18N_CONFORMANCE_POSTGRES_DSN (deprecated aliases: I18N_POSTGRES_DSN, I18N_POSTGRES_URL, POSTGRES_DSN)" 1
  fi

  # 1. Tiered retention, idempotency expiry, and compaction (P7-005).
  run_wrapper_suite retention_compaction conformance scripts/conformance/retention_compaction.sh

  # 2. Tamper-evident audit storage: checkpoints, verified-prefix compaction,
  #    key rotation (P7-003).
  run_wrapper_suite audit_integrity conformance scripts/conformance/audit_integrity.sh

  # 3. Scoped audit reading (P7-004).
  run_wrapper_suite audit_reading conformance scripts/conformance/audit_reading.sh

  # 4. Authorized account recovery and session administration (P7-008).
  run_wrapper_suite account_recovery security scripts/security/account_recovery.sh

  # 5. Pure Go suites: retention, audit, identity internals.
  run_go_test_suite

  # 6. Finalize.
  local finished_at
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  write_result_file "$finished_at"
  if [[ "${#failed_suites[@]}" -gt 0 ]]; then
    local failed_list=""
    local name
    for name in "${failed_suites[@]}"; do
      if [[ -n "$failed_list" ]]; then failed_list+=", "; fi
      failed_list+="$name"
    done
    emit_failed_envelope phase_gate_failed \
      "phase gate 7 failed suite(s): $failed_list; per-suite evidence in $evidence_dir/suites" 1
  fi
  if [[ "${#leg_problems[@]}" -gt 0 ]]; then
    local problem_list=""
    local problem
    for problem in "${leg_problems[@]}"; do
      if [[ -n "$problem_list" ]]; then problem_list+=", "; fi
      problem_list+="$problem"
    done
    emit_failed_envelope backend_leg_evidence_missing \
      "phase gate 7 suite(s) passed without complete dual-backend leg evidence: $problem_list" 1
  fi
  emit_passed_envelope "$finished_at"
}

main "$@"
