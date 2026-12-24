#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=cli_diff_copy` (P4-009, REQ CLT-003,
# CLT-004, DFF-004, API-008). Mirrors the P2-011 CLI wrapper
# (cli_translation_slice.sh): build the CLI workflow adapter and run the
# registered "cli_diff_copy" suite from conformance.SuiteManifest, which
# executes the public client package (api/client) — the same code cmd/i18nctl
# drives — against the real production HTTP surface over real HTTP with real
# API-key credentials on both required backend legs: the receipt-bound diff
# preview with paginated review inspection, the immediate-predecessor copy
# preview + apply with the post-apply P3-001 conditional snapshot refresh
# (200 then 304), the exact-replace preview + apply over a complete canonical
# desired-state payload, and the stale-409 fresh-preview recovery — writing
# the common verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a node runtime and a
# suites.tsv manifest that this repository does not provide, whereas every
# working suite wrapper here is a self-contained bash script that builds a Go
# adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-cli_diff_copy}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "cli_diff_copy" ]]; then
  echo "error: cli_diff_copy wrapper expected suite cli_diff_copy, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/e2e-cli_diff_copy.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
