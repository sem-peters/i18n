#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=environments`
# (P1-009, REQ DOM-006, DOM-011). Mirrors namespaces.sh: build the
# conformance adapter and run the registered "environments" suite from
# conformance.SuiteManifest, which executes the real dual-backend linear
# environment cases — including the first integrated current/future
# virtual-only projection over the real P1-007/P1-008 ports — under every
# selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-environments}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "environments" ]]; then
  echo "error: environments wrapper expected suite environments, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-environments.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
