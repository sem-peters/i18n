#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=public_logout`
# (P2-001, REQ API-008 with the ADR-0018 section 7 contract). Mirrors the
# other security wrappers: build the security suite adapter and run the
# registered "public_logout" suite from conformance.SuiteManifest, which
# executes the activated public localLogout route and its narrow
# post-self_logout replay cases (activation and Phase-1 absence,
# same-revoked-sid + ULID + canonical-payload-hash + original-CSRF-hash
# replay, non-secret original-status replay, 403 ineligible revocation
# reason, 409 sid/payload/CSRF mismatch, 410 expiry, and no session
# resurrection) under both required backend legs and writes the common
# verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-public_logout}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "public_logout" ]]; then
  echo "error: public_logout wrapper expected suite public_logout, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-public_logout.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
