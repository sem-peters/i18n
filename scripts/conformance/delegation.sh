#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=delegation`
# (P2-003, REQ AUTH-005, AUTH-006, API-008, OPS-004). Mirrors the other
# conformance wrappers: build the conformance adapter and run the registered
# "delegation" suite from conformance.SuiteManifest, which executes the P2-003
# DelegationService cases (separate management powers, same-application
# delegation, durable atomic audit, cross-application and instance escalation
# denial, last-owner protection including a concurrent-removal race, and the
# API-008 contract: concurrent single-flight replay, payload-mismatch 409,
# expiry 410, authorize-before-replay ordering, and recorded-failure replay)
# under every selected backend leg and writes the common verification
# envelope. The same suite also maps to `make security SUITE=delegation`; the
# plan assigns both commands the same evidence.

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
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-delegation.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
