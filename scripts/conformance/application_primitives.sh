#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=application_primitives`
# (P1-006, REQ DOM-001, DOM-002, DOM-003). Mirrors migrations.sh: build the
# conformance adapter and run the registered "application_primitives" suite
# from conformance.SuiteManifest, which executes the real dual-backend
# application/membership/grant/approved-revision metadata cases under every
# selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-application_primitives}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "application_primitives" ]]; then
  echo "error: application_primitives wrapper expected suite application_primitives, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-application-primitives.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
