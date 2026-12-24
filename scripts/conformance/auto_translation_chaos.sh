#!/usr/bin/env bash
set -euo pipefail
# Executable mapping for `make conformance SUITE=auto_translation_chaos`.
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-auto_translation_chaos}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
if [[ "$suite" != "auto_translation_chaos" ]]; then
  echo "error: auto_translation_chaos wrapper expected suite auto_translation_chaos, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi
mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-auto_translation_chaos.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT
"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
