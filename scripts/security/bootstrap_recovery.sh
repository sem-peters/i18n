#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=bootstrap_recovery` (P1-005,
# REQ SEC-002, OPS-004). Mirrors the local_sessions wrapper: build the
# security suite adapter and run the registered "bootstrap_recovery" suite
# from conformance.SuiteManifest, which executes the offline bootstrap and
# recovery security cases (local and OIDC administrator bootstrap, one-time
# bootstrap, no default password, single-use recovery credentials, session
# revocation on recovery, recovery-state rotation, credential expiry, and
# public administration-route absence) under both required backend legs and
# writes the common verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bootstrap_recovery}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "bootstrap_recovery" ]]; then
  echo "error: bootstrap_recovery wrapper expected suite bootstrap_recovery, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-bootstrap-recovery.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
