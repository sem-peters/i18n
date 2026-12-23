#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=bulk_overload`
# (P3-008, REQ SEC-004, PERF-002). Mirrors the other security wrappers: build
# the security suite adapter and run the registered "bulk_overload" suite from
# conformance.SuiteManifest, which validates the configurable bulk overload
# controls — export concurrency limits (503 overloaded + Retry-After),
# per-subject export and write rate limits (429 rate_limited + Retry-After),
# configurable body/decoded/values limits (413), and PERF-002 compatibility
# under default limits — under both required backend legs and writes the
# common verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bulk_overload}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "bulk_overload" ]]; then
  echo "error: bulk_overload wrapper expected suite bulk_overload, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-bulk_overload.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
