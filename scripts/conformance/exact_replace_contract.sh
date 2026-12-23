#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=exact_replace_contract`
# (P3-006, REQ API-005, API-008, AUTH-003, DFF-004, DFF-007, DOM-011). Mirrors
# snapshot_reads.sh: build the conformance adapter and run the registered
# "exact_replace_contract" suite from conformance.SuiteManifest, which
# validates the COMPLETE exact-replace contract and golden fixtures —
# environment-scoped target read/write authorization (AUTH-003), desired-state
# completeness (every namespace present, every key explicitly containing every
# locale as string-or-null, all-null keys present, omitted keys deleted,
# omitted namespaces/locales rejected), receipt bindings (target content
# revision, structure revision, desired-payload SHA-256, change-set hash, no
# source revision), the OpenAPI contract skeleton (apply explicitly
# unimplemented until Phase 4), the API-008 idempotency envelope receipt
# binding, and the apply/rollback/retry golden case matrix — under both
# required backend legs and writes the common verification envelope with kind
# "conformance". The same registered suite also runs under
# `make security SUITE=exact_replace_contract` (scripts/security/
# exact_replace_contract.sh), which writes the security-kind envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-exact_replace_contract}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "exact_replace_contract" ]]; then
  echo "error: exact_replace_contract wrapper expected suite exact_replace_contract, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-exact_replace_contract.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
