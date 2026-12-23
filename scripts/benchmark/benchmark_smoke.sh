#!/usr/bin/env bash
# shellcheck disable=SC2154 # Variables are assigned by benchmark_init in common.sh.
set -euo pipefail
# shellcheck source=scripts/benchmark/common.sh
# shellcheck disable=SC1091
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

benchmark_init benchmark_smoke

printf -v native_command '%q ' go run ./cmd/backendsmoke \
  -expected-kind=benchmark -expected-suite=benchmark_smoke \
  -profile=storage-runner-mechanics-v1 \
  -summary="$I18N_SUMMARY_FILE" -evidence-dir="$evidence_dir"
native_command="${native_command% }"
printf '%s\n' "$native_command" > "$evidence_dir/native-command.txt"
chmod 600 "$evidence_dir/native-command.txt"
echo "running: $native_command" >&2

set +e
go run ./cmd/backendsmoke \
  -expected-kind=benchmark -expected-suite=benchmark_smoke \
  -profile=storage-runner-mechanics-v1 \
  -summary="$I18N_SUMMARY_FILE" -evidence-dir="$evidence_dir" \
  > "$native_stdout" 2> "$native_stderr"
native_exit=$?
set -e
cat "$native_stderr" >&2

if [[ ! -s "$I18N_SUMMARY_FILE" ]]; then
  benchmark_emit_common failed native_command_failed "real storage command exited $native_exit without a common envelope; native output is retained in $evidence_dir" || true
  native_exit=1
fi
cp -- "$I18N_SUMMARY_FILE" "$evidence_dir/common-summary.json"
chmod 600 "$evidence_dir/common-summary.json"

set +e
go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite benchmark_smoke \
  --file "$I18N_SUMMARY_FILE" --exit-code "$native_exit" \
  > "$evidence_dir/validated-summary.json" 2> "$evidence_dir/summary-validation-stderr.log"
validation_exit=$?
set -e
if [[ "$validation_exit" -ne 0 ]]; then
  cat "$evidence_dir/summary-validation-stderr.log" >&2
  cp -- "$I18N_SUMMARY_FILE" "$evidence_dir/invalid-common-summary.json"
  if [[ "$native_exit" -eq 0 ]]; then
    native_exit=4
  fi
  benchmark_emit_common failed invalid_summary "real storage command produced an invalid common envelope (command exit $native_exit, validator exit $validation_exit); original evidence is retained in $evidence_dir" || true
  set +e
  go run ./scripts/build/summarycmd validate \
    --expected-kind benchmark --expected-suite benchmark_smoke \
    --file "$I18N_SUMMARY_FILE" --exit-code "$native_exit" \
    > "$evidence_dir/validated-summary.json" 2> "$evidence_dir/summary-validation-stderr.log"
  validation_exit=$?
  set -e
  if [[ "$validation_exit" -ne 0 ]]; then
    cat "$evidence_dir/summary-validation-stderr.log" >&2
    exit 5
  fi
fi

find "$evidence_dir" -type d -exec chmod 700 {} +
find "$evidence_dir" -type f -exec chmod 600 {} +
checksum_tmp="$(mktemp /tmp/opencode/backendsmoke-sha256.XXXXXXXX)"
(
  cd "$evidence_dir"
  find . -type f ! -name SHA256SUMS -exec sha256sum {} + > "$checksum_tmp"
)
sort -k2 "$checksum_tmp" > "$evidence_dir/SHA256SUMS"
rm -f "$checksum_tmp"
chmod 600 "$evidence_dir/SHA256SUMS" "$I18N_SUMMARY_FILE"
exit "$native_exit"
