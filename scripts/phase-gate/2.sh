#!/usr/bin/env bash
set -euo pipefail

# scripts/phase-gate/2.sh — Phase 2 exit gate (standalone, pure bash + go).
#
# Invoked by the verification dispatcher:
#   make phase-gate PHASE=2
#     -> scripts/build/run-suite.sh phase-gate 2
#       -> scripts/phase-gate/2.sh   (this file)
#
# The dispatcher provides I18N_SUMMARY_FILE, I18N_SUITE_KIND=phase-gate,
# I18N_SUITE_SELECTOR=2, I18N_EVIDENCE_DIR and I18N_ARTIFACT_DIR, then
# validates the envelope this script writes to I18N_SUMMARY_FILE with:
#   go run ./scripts/build/summarycmd validate --file "$I18N_SUMMARY_FILE" \
#     --exit-code <exit> --expected-kind phase-gate --expected-suite 2
#
# Phase 2 exit gate (docs/implementation-plan.md, "Phase 2 exit gate"):
# authorized structure endpoints work through REST, and translation workflows
# work through REST, SPA, and CLI on both databases; instance-administrator-
# only application creation assigns the initial Owner through the API; API-key
# role/direct-grant revocation is immediate; and authorization and
# optimistic-concurrency attacks fail closed.
#
# This script is deliberately standalone: it does NOT source
# scripts/phase-gate/common.sh or scripts/conformance/common.sh (both require
# node, which is not available in this environment). All suites run
# SEQUENTIALLY so PostgreSQL connections are never exhausted, and the direct
# go test invocation uses -p 1.
#
# Modeling notes (deviations from scripts/phase-gate/1.sh, deliberately
# minimal):
#   * Identity, result schema phase field, evidence paths, and log lines use
#     phase/selector 2 instead of 1.
#   * The requirements list is the union of the P2-001..P2-014 REQ tags.
#   * run_wrapper_suite accepts an optional fourth argument RECORD_NAME. Four
#     registered suites (authorization_matrix, delegation, application_creation,
#     api_keys) are assigned BOTH `make security SUITE=<name>` and
#     `make conformance SUITE=<name>` evidence by the plan, so they run twice
#     under the same registered suite name with different envelope kinds. The
#     wrapper contract and summarycmd identity validation still bind to the
#     registered suite name; RECORD_NAME only disambiguates the per-suite
#     evidence directory and the gate-level suite/leg records ("<name>@<kind>").
#   * The pure-Go leg runs the Phase 2 internal packages (authorization engine,
#     access/grants, idempotency, request scopes, translations, structure,
#     applications, api/client, canonical, catalog, spaassets, storage, audit,
#     and the domain semantics they extend) instead of the Phase 1 set.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

# Defensive PATH setup so standalone invocations find the same toolchain the
# dispatcher environment provides.
if [[ -n "${GOROOT:-}" && -d "$GOROOT/bin" ]]; then
  PATH="$GOROOT/bin:$PATH"
fi
if [[ -n "${GOPATH:-}" && -d "$GOPATH/bin" ]]; then
  PATH="$GOPATH/bin:$PATH"
fi
export PATH

kind="${I18N_SUITE_KIND:-phase-gate}"
selector="${I18N_SUITE_SELECTOR:-2}"
summary_file="${I18N_SUMMARY_FILE:-}"
evidence_dir="${I18N_EVIDENCE_DIR:-}"

requirements="API-001,API-006,API-008,AUTH-002,AUTH-003,AUTH-004,AUTH-005,AUTH-006,AUTH-007,AUTH-008,AUTH-009,AUTH-010,CLT-001,CLT-002,CLT-003,CLT-004,CLT-005,CLT-006,DOM-001,DOM-003,DOM-004,DOM-005,DOM-006,DOM-007,DOM-008,DOM-009,DOM-010,DOM-011,DOM-012,DOM-013,OPS-004,RT-001"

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

# Extract one backend leg status from a compact verified envelope, e.g.
#   {"backends":[{"backend":"sqlite","status":"passed",...},...]}
# Prints nothing when the leg is absent.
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
  evidence_dir="$(mktemp -d "$root_dir/.tmp/phase-gate-2.XXXXXXXX")"
  chmod 700 "$evidence_dir"
fi
result_file="$evidence_dir/phase-gate-2-result.json"

summary_written=0
suite_entries=()        # JSON fragments: per-suite top-level result details
sqlite_leg_entries=()   # JSON fragments: per-suite sqlite leg evidence
postgres_leg_entries=() # JSON fragments: per-suite postgres leg evidence
failed_suites=()        # plain suite names that did not pass
leg_problems=()         # suites whose per-backend leg evidence is incomplete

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
  printf '{"schemaVersion":"i18n.phase-gate-result.v1","phase":2,"status":%s,"startedAt":%s,"finishedAt":%s,"suites":[%s],"failedSuites":[%s]}\n' \
    "$(json_quote "$result_status")" "$(json_quote "$started_at")" \
    "$(json_quote "$finished_at")" "$joined" "$failed_json" > "$result_file"
  chmod 600 "$result_file" 2>/dev/null || true
}

emit_failed_envelope() {
  local code="$1" message="$2" exit_code="$3"
  local finished_at
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  write_result_file "$finished_at"
  local emit_args=(emit --kind phase-gate --suite 2 --status failed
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
    # Last-resort hand-written failed envelope so the dispatcher always sees
    # a non-empty, newline-terminated summary file.
    printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"2","status":"failed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[],"error":{"code":%s,"message":%s}}\n' \
      "$(json_quote "$started_at")" "$(json_quote "$finished_at")" \
      "$(requirements_json_array)" "$(json_quote "$code")" \
      "$(json_quote "$message")" > "$summary_file"
  fi
  chmod 600 "$summary_file" 2>/dev/null || true
  summary_written=1
  printf 'phase-gate 2: FAILED [%s] %s\n' "$code" "$message" >&2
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
  # BackendResult decodes with DisallowUnknownFields, so the leg object may
  # only carry backend/status/result/error; the real-backend metadata lives
  # inside the leg's result payload.
  printf '{"backend":%s,"status":"passed","result":{"real_backend":true,"suites":[%s],"passedCount":%d,"totalCount":%d}}' \
    "$(json_quote "$backend")" "$joined" "${#entries[@]}" "${#entries[@]}"
}

emit_passed_envelope() {
  local finished_at="$1"
  # A passed phase-gate envelope requires exactly one passed sqlite and one
  # passed postgres leg, each with meaningful result evidence, plus a
  # meaningful top-level result (scripts/build/summary/summary.go
  # validatePassedEvidence). summarycmd emit cannot express backend legs, so
  # the envelope is assembled here and self-validated before it is published.
  local envelope
  envelope="$(printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"2","status":"passed","startedAt":%s,"finishedAt":%s,"requirements":%s,"backends":[%s,%s],"result":%s}' \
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
    --expected-kind phase-gate --expected-suite 2 \
    > "$evidence_dir/self-validation.json" 2> "$evidence_dir/self-validation.stderr.log"
  local validate_exit=$?
  set -e
  if [[ "$validate_exit" -ne 0 ]]; then
    cat "$evidence_dir/self-validation.stderr.log" >&2
    emit_failed_envelope invalid_summary \
      "phase gate 2 internal error: assembled passed envelope failed dispatcher validation" 4
  fi
  summary_written=1
  printf 'phase-gate 2: PASSED (all suites passed on both backends)\n' >&2
  exit 0
}

on_exit() {
  local exit_code=$?
  trap - EXIT
  if [[ "$summary_written" != "1" && -n "$summary_file" ]]; then
    set +e
    go run ./scripts/build/summarycmd emit \
      --kind phase-gate --suite 2 --status failed \
      --error-code phase_gate_incomplete \
      --error-message "phase gate 2 exited $exit_code without writing its summary envelope" \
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

# Run one existing wrapper script (conformance, security, or e2e) with an
# isolated per-suite summary file, then validate that summary with summarycmd.
# The dispatcher's I18N_SUMMARY_FILE / I18N_SUITE_KIND / I18N_SUITE_SELECTOR are
# unset for the child so the wrapper cannot mistake the phase-gate identity
# ("2") for its own suite name; the wrapper contract vars are set explicitly.
#
# NAME is the registered conformance.SuiteManifest suite name: it is passed to
# the wrapper as I18N_CONFORMANCE_SUITE and bound into summarycmd validation as
# --expected-suite. RECORD_NAME (optional, default NAME) only labels the
# per-suite evidence directory and the gate-level records, and exists so the
# four suites the plan assigns to both the security and conformance commands
# (authorization_matrix, delegation, application_creation, api_keys) can run
# twice under one registered name without colliding evidence directories.
run_wrapper_suite() {
  local name="$1" expected_kind="$2" script="$3" record_name="${4:-$1}"
  local suite_dir="$evidence_dir/suites/$record_name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  local suite_summary="$suite_dir/summary.json"
  local suite_log="$suite_dir/output.log"

  if [[ ! -f "$root_dir/$script" ]]; then
    printf 'phase-gate 2: suite %s MISSING script %s\n' "$record_name" "$script" >&2
    record_suite "$record_name" "$expected_kind" "failed" 3 "$root_dir/$script" "" ""
    return 0
  fi

  printf 'phase-gate 2: running %s suite %s\n' "$expected_kind" "$record_name" >&2
  local exit_code=0
  set +e
  env -u I18N_SUMMARY_FILE -u I18N_SUITE_KIND -u I18N_SUITE_SELECTOR \
    I18N_CONFORMANCE_SUITE="$name" \
    I18N_CONFORMANCE_SUMMARY_FILE="$suite_summary" \
    bash "$root_dir/$script" > "$suite_log" 2>&1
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
  printf 'phase-gate 2: suite %s exit=%d validation=%d status=%s (sqlite=%s postgres=%s)\n' \
    "$record_name" "$exit_code" "$validation_exit" "$status" \
    "${sqlite_status:-none}" "${postgres_status:-none}" >&2
}

# Pure Go suites: authorization-engine, idempotency, translation-semantics,
# and structure goldens plus the remaining Phase 2 internal package tests.
# Backend-agnostic as a gate leg (package tests that open databases use
# isolated stores and skip their PostgreSQL leg only when no DSN is set), so
# it is recorded as a direct suite and does not contribute backend legs.
run_go_test_suite() {
  local name="go-test-internal"
  local suite_dir="$evidence_dir/suites/$name"
  mkdir -p "$suite_dir"
  chmod 700 "$suite_dir"
  local suite_log="$suite_dir/output.log"
  printf 'phase-gate 2: running pure Go test suites (authorization, idempotency, translation, structure goldens)\n' >&2
  local exit_code=0
  set +e
  go test -count=1 -p 1 \
    ./internal/domain/... \
    ./internal/access/... \
    ./internal/authz/... \
    ./internal/idempotency/... \
    ./internal/reqscope/... \
    ./internal/translations/... \
    ./internal/structure/... \
    ./internal/applications/... \
    ./internal/api/... \
    ./internal/canonical/... \
    ./internal/catalog/... \
    ./internal/spaassets/... \
    ./internal/storage/... \
    ./internal/audit/... > "$suite_log" 2>&1
  exit_code=$?
  set -e
  local status="failed"
  if [[ "$exit_code" -eq 0 ]]; then
    status="passed"
  fi
  chmod 600 "$suite_log" 2>/dev/null || true
  record_suite "$name" "direct" "$status" "$exit_code" "$suite_log" "" ""
  printf 'phase-gate 2: suite %s exit=%d status=%s\n' "$name" "$exit_code" "$status" >&2
}

# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------

main() {
  if [[ -z "$summary_file" ]]; then
    echo "error: I18N_SUMMARY_FILE is required; run via: make phase-gate PHASE=2" >&2
    exit 2
  fi
  if [[ "$kind" != "phase-gate" || "$selector" != "2" ]]; then
    emit_failed_envelope invalid_invocation \
      "phase gate 2 expected I18N_SUITE_KIND=phase-gate and I18N_SUITE_SELECTOR=2, got kind=$kind selector=$selector" 2
  fi

  # Preflight: every dual-backend suite needs a PostgreSQL DSN. The
  # conformance resolver accepts the canonical variable or its deprecated
  # aliases; require at least one so the postgres legs can really run.
  if [[ -z "${I18N_CONFORMANCE_POSTGRES_DSN:-${I18N_POSTGRES_DSN:-${I18N_POSTGRES_URL:-${POSTGRES_DSN:-}}}}" ]]; then
    emit_failed_envelope postgres_dsn_required \
      "phase gate 2 requires a PostgreSQL DSN for the dual-backend legs; set I18N_CONFORMANCE_POSTGRES_DSN (deprecated aliases: I18N_POSTGRES_DSN, I18N_POSTGRES_URL, POSTGRES_DSN)" 1
  fi

  # 1. Authorization engine, roles, delegation, API keys, and request scopes
  #    (P2-001..P2-005). authorization_matrix, delegation, and api_keys carry
  #    both security and conformance evidence per the plan, so each runs once
  #    per command kind under its registered suite name.
  run_wrapper_suite authorization_matrix security scripts/security/authorization_matrix.sh authorization_matrix@security
  run_wrapper_suite authorization_matrix conformance scripts/conformance/authorization_matrix.sh authorization_matrix@conformance
  run_wrapper_suite write_idempotency conformance scripts/conformance/write_idempotency.sh
  run_wrapper_suite public_logout security scripts/security/public_logout.sh
  run_wrapper_suite roles conformance scripts/conformance/roles.sh
  run_wrapper_suite delegation security scripts/security/delegation.sh delegation@security
  run_wrapper_suite delegation conformance scripts/conformance/delegation.sh delegation@conformance
  run_wrapper_suite api_keys security scripts/security/api_keys.sh api_keys@security
  run_wrapper_suite api_keys conformance scripts/conformance/api_keys.sh api_keys@conformance
  run_wrapper_suite request_scopes security scripts/security/request_scopes.sh

  # 2. Translation storage semantics, CRUD/filters, optimistic writes, the
  #    canonical translation API, and operation-level mutation auditing
  #    (P2-006..P2-009, P2-012).
  run_wrapper_suite translation_semantics conformance scripts/conformance/translation_semantics.sh
  run_wrapper_suite translation_crud_filters conformance scripts/conformance/translation_crud_filters.sh
  run_wrapper_suite optimistic_writes conformance scripts/conformance/optimistic_writes.sh
  run_wrapper_suite canonical_translation_api conformance scripts/conformance/canonical_translation_api.sh
  run_wrapper_suite mutation_audit conformance scripts/conformance/mutation_audit.sh

  # 3. Instance-administrator-only application creation with initial-Owner
  #    assignment, and the authorized application-structure endpoints
  #    (P2-013, P2-014). application_creation carries both security and
  #    conformance evidence per the plan.
  run_wrapper_suite application_creation security scripts/security/application_creation.sh application_creation@security
  run_wrapper_suite application_creation conformance scripts/conformance/application_creation.sh application_creation@conformance
  run_wrapper_suite structure_authorization security scripts/security/structure_authorization.sh
  run_wrapper_suite structure_api conformance scripts/conformance/structure_api.sh

  # 4. Pure Go suites: authorization/idempotency/translation/structure
  #    goldens and the remaining Phase 2 internal package tests.
  run_go_test_suite

  # 5. SPA and CLI translation workflow suites (P2-010, P2-011). The SPA
  #    wrappers provision npm/Playwright themselves; this gate stays
  #    standalone bash + go and only invokes them sequentially.
  run_wrapper_suite spa_translation_slice e2e scripts/e2e/spa_translation_slice.sh
  run_wrapper_suite spa_write_idempotency e2e scripts/e2e/spa_write_idempotency.sh
  run_wrapper_suite cli_translation_slice e2e scripts/e2e/cli_translation_slice.sh
  run_wrapper_suite cli_write_idempotency e2e scripts/e2e/cli_write_idempotency.sh
  run_wrapper_suite cli_auth security scripts/security/cli_auth.sh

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
      "phase gate 2 failed suite(s): $failed_list; per-suite evidence in $evidence_dir/suites" 1
  fi
  if [[ "${#leg_problems[@]}" -gt 0 ]]; then
    local problem_list=""
    local problem
    for problem in "${leg_problems[@]}"; do
      if [[ -n "$problem_list" ]]; then problem_list+=", "; fi
      problem_list+="$problem"
    done
    emit_failed_envelope backend_leg_evidence_missing \
      "phase gate 2 suite(s) passed without complete dual-backend leg evidence: $problem_list" 1
  fi
  emit_passed_envelope "$finished_at"
}

main "$@"
