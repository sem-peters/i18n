#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=version_compatibility` (P8-005, REQ
# OPS-002, API-001, API-008, CLT-004). Builds the CLI workflow adapter and
# runs the registered "version_compatibility" suite from
# conformance.SuiteManifest, which certifies the within-major CLI/server pair
# matrix (internal/compatibility) against the real P2-009 canonical
# translation HTTP surface over real HTTP with real API-key credentials: the
# pair policy matrix, the current pair's API-008 idempotency contract (ULID
# replay, payload-mismatch 409, retention-expiry 410 with no re-execution),
# a raw frozen-stable-contract previous-minor client against the current
# server, and the current public client against a minimal-envelope
# previous-minor server shim — under both required backend legs, writing the
# common verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a node runtime and a
# suites.tsv manifest that this repository does not provide, whereas every
# working suite wrapper here is a self-contained bash script that builds a Go
# adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-version_compatibility}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "version_compatibility" ]]; then
  echo "error: version_compatibility wrapper expected suite version_compatibility, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/e2e-version_compatibility.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
