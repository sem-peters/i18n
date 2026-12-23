#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=oidc` (P1-004, REQ AUTH-001,
# SEC-001). Mirrors the local_sessions wrapper: build the security suite
# adapter and run the registered "oidc" suite from conformance.SuiteManifest,
# which executes the browser OIDC authorization-code flow security cases
# (authorization URL generation with state/nonce/PKCE, callback validation,
# identity mapping with no auto-provisioning, transport mode, audit action
# contracts, and CLI-server-route absence) against a fake in-process provider
# under both required backend legs and writes the common verification
# envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-oidc}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "oidc" ]]; then
  echo "error: oidc wrapper expected suite oidc, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-oidc.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
