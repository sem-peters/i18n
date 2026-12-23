#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=authorization_matrix`
# (P2-001, REQ AUTH-002, AUTH-003, AUTH-010). Mirrors the other security
# wrappers: build the security suite adapter and run the registered
# "authorization_matrix" suite from conformance.SuiteManifest, which executes
# the P2-001 authorization engine cases (default-deny, grant union,
# read/write independence, scope inheritance, every AUTH-003 matrix action
# check, cache invalidation, the AUTH-010 instance-vs-application boundary,
# and P1-005 instance-administrator-marker enforcement) under both required
# backend legs and writes the common verification envelope with kind
# "security". The same suite also maps to `make conformance
# SUITE=authorization_matrix`; the plan assigns both commands the same
# evidence.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-authorization_matrix}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "authorization_matrix" ]]; then
  echo "error: authorization_matrix wrapper expected suite authorization_matrix, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-authorization_matrix.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
