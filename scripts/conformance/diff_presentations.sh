#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=diff_presentations`
# (P4-002, REQ DFF-002, API-001). Mirrors diff_taxonomy.sh: build the
# conformance adapter and run the registered "diff_presentations" suite from
# conformance.SuiteManifest, which executes the real dual-backend HTTP diff
# presentation cases of internal/api/translationapi over the P4-001
# Service.DiffEnvironments one-snapshot diff — the summary counts, the
# deterministic paginated value details, the key summaries, and the full
# diff export all sharing one snapshot revision, with cursor-bound snapshot
# staleness (409 revision_conflict), fail-closed both-sides authorization,
# grant-independent validation, the missing-versus-empty wire distinction,
# and the empty-diff presentations — against the current production
# migrations under every selected backend leg and writes the common
# verification envelope. It claims no preview receipts (P4-003 owns those).

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-diff_presentations}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "diff_presentations" ]]; then
  echo "error: diff_presentations wrapper expected suite diff_presentations, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-diff_presentations.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
