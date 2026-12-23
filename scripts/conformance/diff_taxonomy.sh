#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=diff_taxonomy`
# (P4-001, REQ DFF-001, DFF-002). Mirrors translation_semantics.sh: build the
# conformance adapter and run the registered "diff_taxonomy" suite from
# conformance.SuiteManifest, which executes the real dual-backend directional
# environment diff cases of internal/translations Service.DiffEnvironments at
# the service level — the complete key/value creation, modification, and
# deletion taxonomy in either direction over a golden matrix, missing versus
# empty distinctness, identical-environment rejection, unknown-environment
# and cross-application classification, fail-closed both-sides authorization,
# never-written environments, revision vectors matching independent reads,
# one-coherent-snapshot behavior under concurrent writers, and the pinned
# deterministic change-set hash — against the current production migrations
# under every selected backend leg and writes the common verification
# envelope. It claims no HTTP presentation routes, pagination, or receipt
# binding (P4-002/P4-003 own those).

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-diff_taxonomy}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "diff_taxonomy" ]]; then
  echo "error: diff_taxonomy wrapper expected suite diff_taxonomy, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-diff_taxonomy.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
