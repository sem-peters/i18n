#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=application_creation`
# (P2-013, REQ DOM-003, AUTH-004, AUTH-010, OPS-004, API-001, API-008).
# Mirrors the other security wrappers: build the security suite adapter and
# run the registered "application_creation" suite from
# conformance.SuiteManifest, which executes the P2-013 application-creation
# cases (instance-administrator-only creation, default/designated initial
# Owner with full application grants, existing-user enforcement, no implicit
# resources, application-access-administrator and API-key installation-
# escalation denial, cross-application idempotency scope isolation, atomic
# full-aggregate rollback, audit evidence, and the API-008 contract:
# concurrent single-flight replay, payload-mismatch 409, duplicate-slug
# recorded 409 replay, expiry 410) under both required backend legs and
# writes the common verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-application_creation}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "application_creation" ]]; then
  echo "error: application_creation wrapper expected suite application_creation, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-application_creation.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
"$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
