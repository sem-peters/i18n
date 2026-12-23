#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=deletion_primitives`
# (P1-010, REQ DOM-010, OPS-004). Mirrors environments.sh: build the
# conformance adapter and run the registered "deletion_primitives" suite from
# conformance.SuiteManifest, which executes the real dual-backend
# structure-only deletion cases — fixture extraction and complete
# current-production-DDL revalidation on both backends before fixture use,
# impact counting for each deletion type, environment re-linking,
# source-language protection, the internal confirmation hook contract, the
# audit-hook contract, and rollback checks — under every selected backend leg
# and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-deletion_primitives}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "deletion_primitives" ]]; then
  echo "error: deletion_primitives wrapper expected suite deletion_primitives, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-deletion_primitives.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
