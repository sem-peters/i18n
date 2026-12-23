#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=local_sessions` (P1-003, REQ
# AUTH-001, SEC-001, SEC-003). Mirrors the conformance wrappers: build the
# security suite adapter and run the registered "local_sessions" suite from
# conformance.SuiteManifest, which executes the local-account/SPA-session
# security cases (HTTPS, loopback HTTP, non-loopback HTTP, CSRF, CORS
# transport-policy mode matrix plus session lifecycle, login throttling,
# audit action contracts, and public-route absence) under both required
# backend legs and writes the common verification envelope with kind
# "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-local_sessions}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "local_sessions" ]]; then
  echo "error: local_sessions wrapper expected suite local_sessions, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-local_sessions.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
