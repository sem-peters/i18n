#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=structure_authorization`
# (P2-014, REQ API-001, API-008, AUTH-003, DOM-001, DOM-004, DOM-005, DOM-006).
# Provided for completeness alongside scripts/security/structure_authorization.sh
# (the plan-prescribed `make security SUITE=structure_authorization` mapping):
# the same registered "structure_authorization" suite from
# conformance.SuiteManifest run through the conformance adapter, executing the
# P2-014 structure-authorization cases (AUTH-003 scope-matrix separation,
# instance-administrator boundary, API-key cross-application bind, the read
# any-access rule, and grant-independent validation) under every selected
# backend leg and writing the common verification envelope with kind
# "conformance".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-structure_authorization}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "structure_authorization" ]]; then
  echo "error: structure_authorization wrapper expected suite structure_authorization, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-structure_authorization.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
