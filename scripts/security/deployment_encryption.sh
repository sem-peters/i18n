#!/usr/bin/env bash
set -euo pipefail
# Executable mapping for `make security SUITE=deployment_encryption` (P8-008).
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-deployment_encryption}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
if [[ "$suite" != "deployment_encryption" ]]; then
  echo "error: deployment_encryption wrapper expected suite deployment_encryption, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi
mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-deployment_encryption.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT
"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
