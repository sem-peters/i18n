#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

test_root="$(mktemp -d "${TMPDIR:-/tmp}/i18n-benchmark-identity-test.XXXXXXXX")"
summary_file="$test_root/summary.json"
set +e
I18N_SUMMARY_FILE="$summary_file" \
I18N_SUITE_KIND=benchmark \
I18N_SUITE_SELECTOR=benchmark_smoke \
I18N_EVIDENCE_DIR="$test_root/evidence" \
  scripts/benchmark/dataset_validation.sh \
  > "$test_root/stdout.log" 2> "$test_root/stderr.log"
status=$?
set -e

if [[ "$status" -ne 2 ]]; then
  echo "error: wrong-suite wrapper exit = $status, want 2" >&2
  exit 1
fi
if [[ -e "$test_root/evidence" ]]; then
  echo "error: wrong-suite invocation reached native evidence creation" >&2
  exit 1
fi

go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite dataset_validation \
  --file "$summary_file" --exit-code "$status" \
  > "$test_root/validated-summary.json"
grep -q '"suite":"dataset_validation"' "$summary_file"
grep -q '"status":"invalid_invocation"' "$summary_file"
grep -q '"code":"wrong_suite"' "$summary_file"

set +e
go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite benchmark_smoke \
  --file "$summary_file" --exit-code "$status" \
  > "$test_root/wrong-suite-validation.json" 2> "$test_root/wrong-suite-validation.log"
wrong_suite_status=$?
set -e
if [[ "$wrong_suite_status" -eq 0 ]]; then
  echo "error: summary validator accepted the wrong expected suite" >&2
  exit 1
fi

printf 'wrong-suite regression passed; retained evidence: %s\n' "$test_root"
