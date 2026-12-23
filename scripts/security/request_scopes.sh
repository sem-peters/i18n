#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=request_scopes`
# (P2-005, REQ AUTH-009, API-001). Mirrors the other security wrappers: build
# the security suite adapter and run the registered "request_scopes" suite
# from conformance.SuiteManifest, which executes the P2-005 fail-closed
# request-scope middleware cases (subject construction from the session
# cookie and the API-key bearer credential with the SEC-003 transport-mode
# table, the API-key authn-gating invariant, mixed-scope direct reads and
# writes failing wholly with nothing partially applied, collection listings
# filtered to authorized items, the consistent optional 404 anti-enumeration
# policy for single-resource lookups, uniform application-existence shaping,
# the API-key single-application binding, and the instance-administrator
# boundary) under both required backend legs and writes the common
# verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-request_scopes}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "request_scopes" ]]; then
  echo "error: request_scopes wrapper expected suite request_scopes, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-request_scopes.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
