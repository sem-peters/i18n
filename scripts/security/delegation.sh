#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=delegation`
# (P2-003, REQ AUTH-005, AUTH-006, API-008, OPS-004). Mirrors the other
# security wrappers: build the security suite adapter and run the registered
# "delegation" suite from conformance.SuiteManifest, which executes the P2-003
# DelegationService cases (separate management powers, same-application
# delegation of scopes the caller does not hold, durable atomic audit of every
# delegation, cross-application and instance escalation denial, last-owner
# protection including a concurrent-removal race, and the API-008 contract:
# concurrent single-flight replay, payload-mismatch 409, expiry 410,
# authorize-before-replay ordering, and recorded-failure replay) under both
# required backend legs and writes the common verification envelope with kind
# "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-delegation}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "delegation" ]]; then
  echo "error: delegation wrapper expected suite delegation, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-delegation.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
