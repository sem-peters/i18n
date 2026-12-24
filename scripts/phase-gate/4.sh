#!/usr/bin/env bash
set -euo pipefail

# scripts/phase-gate/4.sh — Phase 4 exit gate (standalone, pure bash + go).
#
# Invoked by the verification dispatcher:
#   make phase-gate PHASE=4
#     -> scripts/build/run-suite.sh phase-gate 4
#       -> scripts/phase-gate/4.sh   (this file)
#
# Phase 4 exit gate (docs/implementation-plan.md, "Phase 4 exit gate"):
# reviewed copy and exact replace are atomic, receipt-bound, idempotent, and
# usable through SPA and CLI on both databases; stale or tampered reviews
# cannot apply; durable post-commit events and explicit authorized REST
# snapshot refresh pass. WebSocket client convergence is assessed in Phase 5,
# not this gate.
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
selector="${I18N_SUITE_SELECTOR:-4}"
summary_file="${I18N_SUMMARY_FILE:-}"
evidence_dir="${I18N_EVIDENCE_DIR:-}"

requirements="API-001,API-005,API-008,AUTH-003,CLT-001,CLT-003,CLT-004,CLT-006,DFF-001,DFF-002,DFF-003,DFF-004,DFF-005,DFF-006,DFF-007,DOM-006,DOM-011,PERF-004,PERF-005,RT-003"

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------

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

# ---------------------------------------------------------------------------
# state
# ---------------------------------------------------------------------------

if [[ -z "$evidence_dir" ]]; then
  mkdir -p "$root_dir/.tmp"
  evidence_dir="$(mktemp -d "$root_dir/.tmp/phase-gate-4.XXXXXXXX")"
  chmod 700 "$evidence_dir"
fi
result_file="$evidence_dir/phase-gate-4-result.json"

summary_written=0
suite_entries=()
sqlite_leg_entries=()
postgres_leg_entries=()
failed_suites=()
leg_problems=()

# ---------------------------------------------------------------------------
# envelope writers
# ---------------------------------------------------------------------------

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
  printf '{"schemaVersion":"i18n.phase-gate-result.v1","phase":4,"status":%s,"startedAt":%s,"finishedAt":%s,"suites":[%s],"failedSuites":[%s]}\n' \
    "$(json_quote "$result_status")" "$(json_quote "$started_at")" \
    "$(json_quote "$finished_at")" "$joined" "$failed_json" > "$result_file"
  chmod 600 "$result_file" 2>/dev/null || true
}

emit_failed_envelope() {
  local code="$1" message="$2" exit_code="$3"
  local finished_at
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  write_result_file "$finished_at"
  local emit_args=(emit --kind phase-gate --suite 4 --status failed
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
    printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"4","status":"failed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[],"error":{"code":%s,"message":%s}}\n' \
      "$(json_quote "$started_at")" "$(json_quote "$finished_at")" \
      "$(requirements_json_array)" "$(json_quote "$code")" \
      "$(json_quote "$message")" > "$summary_file"
  fi
  chmod 600 "$summary_file" 2>/dev/null || true
  summary_written=1
  printf 'phase-gate 4: FAILED [%s] %s\n' "$code" "$message" >&2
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
  envelope="$(printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"4","status":"passed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[%s,%s],"result":%s}' \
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
    --expected-kind phase-gate --expected-suite 4 \
    > "$evidence_dir/self-validation.json" 2> "$evidence_dir/self-validation.stderr.log"
  local validate_exit=$?
  set -e
  if [[ "$validate_exit" -ne 0 ]]; then
    cat "$evidence_dir/self-validation.stderr.log" >&2
    emit_failed_envelope invalid_summary \
      "phase gate 4 internal error: assembled passed envelope failed dispatcher validation" 4
  fi
  summary_written=1
  printf 'phase-gate 4: PASSED (all suites passed on both backends)\n' >&2
  exit 0
}

on_exit() {
  local exit_code=$?
  trap - EXIT
  if [[ "$summary_written" != "1" && -n "$summary_file" ]]; then
    set +e
    go run ./scripts/build/summarycmd emit \
      --kind phase-gate --suite 4 --status failed \
      --error-code phase_gate_incomplete \
      --error-message "phase gate 4 exited $exit_code without writing its summary envelope" \
      --requirements "$requirements" > "$summary_file" 2>/dev/null
    set -e
  fi
  exit "$exit_code"
}
trap on_exit EXIT

# ---------------------------------------------------------------------------
# suite runners
# ---------------------------------------------------------------------------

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
    printf 'phase-gate 4: suite %s MISSING script %s\n' "$record_name" "$script" >&2
    record_suite "$record_name" "$expected_kind" "failed" 3 "$root_dir/$script" "" ""
    return 0
  fi

  printf 'phase-gate 4: running %s suite %s\n' "$expected_kind" "$record_name" >&2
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
  printf 'phase-gate 4: suite %s exit=%d validation=%d status=%s (sqlite=%s postgres=%s)\n' \
    "$record_name" "$exit_code" "$validation_exit" "$status" \
    "${sqlite_status:-none}" "${postgres_status:-none}" >&2
}

run_go_test_suite() {
  local name="go-test-internal"
  local suite_dir="$evidence_dir/suites/$name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  local suite_log="$suite_dir/output.log"
  printf 'phase-gate 4: running pure Go test suites (outbox, receipts, translations)\n' >&2
  local exit_code=0
  set +e
  go test -count=1 -p 1 \
    ./internal/outbox/... \
    ./internal/receipts/... \
    ./internal/translations/... > "$suite_log" 2>&1
  exit_code=$?
  set -e
  local status="failed"
  if [[ "$exit_code" -eq 0 ]]; then
    status="passed"
  fi
  chmod 600 "$suite_log" 2>/dev/null || true
  record_suite "$name" "direct" "$status" "$exit_code" "$suite_log" "" ""
  printf 'phase-gate 4: suite %s exit=%d status=%s\n' "$name" "$exit_code" "$status" >&2
}

# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------

main() {
  if [[ -z "$summary_file" ]]; then
    echo "error: I18N_SUMMARY_FILE is required; run via: make phase-gate PHASE=4" >&2
    exit 2
  fi
  if [[ "$kind" != "phase-gate" || "$selector" != "4" ]]; then
    emit_failed_envelope invalid_invocation \
      "phase gate 4 expected I18N_SUITE_KIND=phase-gate and I18N_SUITE_SELECTOR=4, got kind=$kind selector=$selector" 2
  fi

  if [[ -z "${I18N_CONFORMANCE_POSTGRES_DSN:-${I18N_POSTGRES_DSN:-${I18N_POSTGRES_URL:-${POSTGRES_DSN:-}}}}" ]]; then
    emit_failed_envelope postgres_dsn_required \
      "phase gate 4 requires a PostgreSQL DSN for the dual-backend legs; set I18N_CONFORMANCE_POSTGRES_DSN (deprecated aliases: I18N_POSTGRES_DSN, I18N_POSTGRES_URL, POSTGRES_DSN)" 1
  fi

  # 1. Directional diff computation and presentation APIs (P4-001, P4-002).
  run_wrapper_suite diff_taxonomy conformance scripts/conformance/diff_taxonomy.sh
  run_wrapper_suite diff_presentations conformance scripts/conformance/diff_presentations.sh

  # 2. Preview receipts and shared idempotency primitives (P4-003).
  run_wrapper_suite diff_receipts conformance scripts/conformance/diff_receipts.sh
  run_wrapper_suite diff_receipts security scripts/security/diff_receipts.sh diff_receipts@security

  # 3. Previous-environment mirror planning (P4-004).
  run_wrapper_suite copy_planning conformance scripts/conformance/copy_planning.sh

  # 4. Generic transactional outbox primitive (P4-005).
  run_wrapper_suite outbox_primitive conformance scripts/conformance/outbox_primitive.sh

  # 5. Atomic copy with transactional outbox (P4-006).
  run_wrapper_suite atomic_copy conformance scripts/conformance/atomic_copy.sh
  run_wrapper_suite copy_outbox_integration conformance scripts/conformance/copy_outbox_integration.sh

  # 6. Canonical exact replace (P4-007).
  run_wrapper_suite exact_replace conformance scripts/conformance/exact_replace.sh
  run_wrapper_suite exact_replace security scripts/security/exact_replace.sh exact_replace@security

  # 7. SPA diff/copy/replace review (P4-008).
  run_wrapper_suite spa_diff_copy e2e scripts/e2e/spa_diff_copy.sh
  run_wrapper_suite spa_diff_copy_idempotency e2e scripts/e2e/spa_diff_copy_idempotency.sh

  # 8. CLI diff/copy/replace commands (P4-009).
  run_wrapper_suite cli_diff_copy e2e scripts/e2e/cli_diff_copy.sh
  run_wrapper_suite cli_diff_copy_idempotency e2e scripts/e2e/cli_diff_copy_idempotency.sh

  # 9. Pure Go suites: outbox, receipts, translations internals.
  run_go_test_suite

  # 10. Finalize.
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
      "phase gate 4 failed suite(s): $failed_list; per-suite evidence in $evidence_dir/suites" 1
  fi
  if [[ "${#leg_problems[@]}" -gt 0 ]]; then
    local problem_list=""
    local problem
    for problem in "${leg_problems[@]}"; do
      if [[ -n "$problem_list" ]]; then problem_list+=", "; fi
      problem_list+="$problem"
    done
    emit_failed_envelope backend_leg_evidence_missing \
      "phase gate 4 suite(s) passed without complete dual-backend leg evidence: $problem_list" 1
  fi
  emit_passed_envelope "$finished_at"
}

main "$@"
