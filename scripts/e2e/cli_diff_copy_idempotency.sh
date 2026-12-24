#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=cli_diff_copy_idempotency` (P4-009,
# REQ API-008, CLT-004, DFF-004). Mirrors the P2-011 CLI wrapper
# (cli_write_idempotency.sh): build the CLI workflow adapter and run the
# registered "cli_diff_copy_idempotency" suite from
# conformance.SuiteManifest, which executes the public client package
# (api/client) — the same code cmd/i18nctl drives — against the real
# production HTTP surface over real HTTP with real API-key credentials on
# both required backend legs, proving the API-008 four-case rendering through
# the receipt-bound apply flows: same-key replay of the original result
# (marked), same-key different-payload 409, expired-key 410 without
# re-execution, receipt-expiry 409 handling, concurrent same-key
# single-flight, and the never-bypass-review refusal of an apply without a
# receipt — writing the common verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a node runtime and a
# suites.tsv manifest that this repository does not provide, whereas every
# working suite wrapper here is a self-contained bash script that builds a Go
# adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-cli_diff_copy_idempotency}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "cli_diff_copy_idempotency" ]]; then
  echo "error: cli_diff_copy_idempotency wrapper expected suite cli_diff_copy_idempotency, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/e2e-cli_diff_copy_idempotency.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
