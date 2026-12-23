#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=roles`
# (P2-002, REQ AUTH-004, API-008). Mirrors the other conformance wrappers:
# build the conformance adapter and run the registered "roles" suite from
# conformance.SuiteManifest, which executes the custom-role and direct-grant
# cases (user assignment, direct grants, template creation, role editing,
# immediate revocation through the decision-input cache, cross-application
# isolation, scope-vocabulary validation, concurrent single-flight replay,
# payload-mismatch 409, recorded-failure replay, and expiry 410 without
# re-execution) under every selected backend leg and writes the common
# verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-roles}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "roles" ]]; then
  echo "error: roles wrapper expected suite roles, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-roles.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
