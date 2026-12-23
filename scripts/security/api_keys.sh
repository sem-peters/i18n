#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=api_keys`
# (P2-004, REQ AUTH-004, AUTH-007, AUTH-008, API-008). Mirrors the other
# security wrappers: build the security suite adapter and run the registered
# "api_keys" suite from conformance.SuiteManifest, which executes the P2-004
# APIKeyService cases (secret lifecycle with 256-bit entropy and keyed-hash-only
# storage, one-time display, expiration, disable/revoke, rotation overlap,
# last-used metadata, role and direct-grant assignment with immediate
# enforcement, revocation, creator departure, management authorization,
# durable audit, and the API-008 contract: concurrent single-flight replay,
# payload-mismatch 409, expiry 410, and secret-replay redaction) under both
# required backend legs and writes the common verification envelope with kind
# "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-api_keys}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "api_keys" ]]; then
  echo "error: api_keys wrapper expected suite api_keys, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-api_keys.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
