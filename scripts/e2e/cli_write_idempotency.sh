#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=cli_write_idempotency` (P2-011, REQ
# API-008, CLT-004). Mirrors the standalone security wrappers: build the CLI
# workflow adapter and run the registered "cli_write_idempotency" suite from
# conformance.SuiteManifest, which executes the public client package
# (api/client) against the real P2-009 canonical translation HTTP surface over
# real HTTP with real API-key credentials and the real API-008 idempotency
# primitive. The suite is the idempotency-focused view of the CLI slice: the
# API-008 four-case rendering through the client (first-execution success,
# recorded failure, replay, payload-mismatch 409), the retention-expiry 410
# boundary with no re-execution, and concurrent single-flight coordination —
# under both required backend legs, writing the common verification envelope
# with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a node runtime and a
# suites.tsv manifest that this repository does not provide, whereas every
# working suite wrapper here is a self-contained bash script that builds a Go
# adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-cli_write_idempotency}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "cli_write_idempotency" ]]; then
  echo "error: cli_write_idempotency wrapper expected suite cli_write_idempotency, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/e2e-cli_write_idempotency.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
