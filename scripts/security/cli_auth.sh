#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=cli_auth` (P2-011, REQ CLT-005,
# CLT-002, CLT-004). Mirrors the standalone security wrappers (local_sessions.sh,
# api_keys.sh): build the CLI workflow adapter and run the registered "cli_auth"
# suite from conformance.SuiteManifest, which executes the public client package
# (api/client) against the real P2-009 HTTP surface with real API-key credentials
# under both required backend legs, writing the common verification envelope with
# kind "security".
#
# Scope is the IMPLEMENTABLE subset of the plan's cli_auth case list: API-key
# credential authentication, credential revocation taking effect (the logout
# lifecycle), and protected secret handling in transit. The done-when text also
# names "local login, OIDC device flow, and token expiry/refresh", but the P2-001
# server routes for those flows are contract-only until the server task that
# mounts them lands (ADR-0021); they are externally blocked, not CLI defects, and
# are reconciled in ADR-0039 (round-1 MAJOR-8).
#
# The wrapper is deliberately standalone (it does not source a shared framework):
# every working suite wrapper here is a self-contained bash script that builds a
# Go adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-cli_auth}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "cli_auth" ]]; then
  echo "error: cli_auth wrapper expected suite cli_auth, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-cli_auth.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind security
status=$?
set -e
exit "$status"
