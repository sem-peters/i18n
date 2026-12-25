#!/usr/bin/env bash
set -euo pipefail
# Executable mapping for `make conformance SUITE=full` (P9-001, REQ ARC-003).
# Runs EVERY suite registered in conformance.SuiteManifest sequentially
# against both required backends (SQLite and PostgreSQL) and aggregates the
# per-suite verification envelopes into one full-run envelope. The run passes
# only when every suite passes on both backends with no skipped applicable
# test; per-suite summaries are retained as evidence. Requirement completion
# remains subject to final traceability (P9-009) — this run is the evidence
# corpus, not the completion mark.
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-full}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "full" ]]; then
  echo "error: full wrapper expected suite full, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-full.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance

mapfile -t suites < <("$work_dir/conformance" -list)
total=${#suites[@]}
if [[ "$total" -eq 0 ]]; then
  echo "error: no suites registered in conformance.SuiteManifest" >&2
  exit 3
fi

extract_status() {
  local file="$1"
  grep -o '"status":"[a-z_]*"' "$file" 2>/dev/null | head -1 | sed -E 's/.*"status":"([a-z_]+)".*/\1/'
}

extract_backend_status() {
  local file="$1" backend="$2"
  grep -o "\"backend\":\"$backend\",\"status\":\"[a-z_]*\"" "$file" 2>/dev/null | head -1 | sed -E 's/.*"status":"([a-z_]+)".*/\1/'
}

passed=0
failed_suites=()
suite_entries=()
for name in "${suites[@]}"; do
  suite_summary="$work_dir/$name.summary.json"
  suite_log="$work_dir/$name.log"
  set +e
  I18N_CONFORMANCE_SUITE="$name" \
  I18N_CONFORMANCE_SUMMARY_FILE="$suite_summary" \
    "$work_dir/conformance" -suite "$name" -summary "$suite_summary" > "$suite_log" 2>&1
  exit_code=$?
  set -e
  status="$(extract_status "$suite_summary")"
  sqlite_status="$(extract_backend_status "$suite_summary" sqlite)"
  postgres_status="$(extract_backend_status "$suite_summary" postgres)"
  if [[ "$exit_code" -eq 0 && "$status" == "passed" && "$sqlite_status" == "passed" && "$postgres_status" == "passed" ]]; then
    passed=$((passed + 1))
    suite_entries+=("{\"name\":\"$name\",\"status\":\"passed\",\"sqlite\":\"$sqlite_status\",\"postgres\":\"$postgres_status\"}")
    printf 'full: %s passed (sqlite=%s postgres=%s)\n' "$name" "$sqlite_status" "$postgres_status" >&2
  else
    failed_suites+=("$name")
    suite_entries+=("{\"name\":\"$name\",\"status\":\"${status:-missing}\",\"sqlite\":\"${sqlite_status:-missing}\",\"postgres\":\"${postgres_status:-missing}\",\"exitCode\":$exit_code}")
    printf 'full: %s FAILED (exit=%d status=%s sqlite=%s postgres=%s)\n' "$name" "$exit_code" "${status:-missing}" "${sqlite_status:-missing}" "${postgres_status:-missing}" >&2
  fi
done

finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
joined=""
for entry in "${suite_entries[@]}"; do
  if [[ -n "$joined" ]]; then joined+=","; fi
  joined+="$entry"
done
failed_json=""
for name in "${failed_suites[@]:-}"; do
  [[ -z "$name" ]] && continue
  if [[ -n "$failed_json" ]]; then failed_json+=","; fi
  failed_json+="\"$name\""
done

if [[ "${#failed_suites[@]}" -eq 0 ]]; then
  status="passed"
  leg_status="passed"
else
  status="failed"
  leg_status="failed"
fi

# Keep the evidence directory when the run fails so operators can inspect
# per-suite logs; successful runs clean up through the trap.
if [[ "$status" != "passed" ]]; then
  trap - EXIT
  printf 'full: evidence retained at %s\n' "$work_dir" >&2
fi

printf '{"schemaVersion":"i18n.verification-result.v1","kind":"conformance","suite":"full","status":"%s","startedAt":"%s","finishedAt":"%s","requirements":["ARC-003"],"backends":[{"backend":"sqlite","status":"%s","result":{"real_backend":true,"suitesPassed":%d,"suitesTotal":%d}},{"backend":"postgres","status":"%s","result":{"real_backend":true,"suitesPassed":%d,"suitesTotal":%d}}],"result":{"schemaVersion":"i18n.full-conformance-result.v1","totalSuites":%d,"passedSuites":%d,"failedSuites":[%s],"suites":[%s],"scope":"Executable suite evidence only; requirement completion remains subject to final traceability (P9-009)."}}\n' \
  "$status" "$started_at" "$finished_at" \
  "$leg_status" "$passed" "$total" \
  "$leg_status" "$passed" "$total" \
  "$total" "$passed" "$failed_json" "$joined" > "$summary_file"
chmod 600 "$summary_file" 2>/dev/null || true

if [[ "$status" != "passed" ]]; then
  printf 'full: FAILED (%d/%d suites passed); failed: %s\n' "$passed" "$total" "${failed_suites[*]:-}" >&2
  exit 1
fi
printf 'full: PASSED (%d/%d suites on both backends)\n' "$passed" "$total" >&2
exit 0
