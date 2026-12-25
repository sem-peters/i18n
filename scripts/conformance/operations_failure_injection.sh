#!/usr/bin/env bash
set -euo pipefail
# Executable mapping for `make conformance SUITE=operations_failure_injection` (P8-011).
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-operations_failure_injection}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
if [[ "$suite" != "operations_failure_injection" ]]; then
  echo "error: operations_failure_injection wrapper expected suite operations_failure_injection, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi
mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-operations_failure_injection.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT
"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
