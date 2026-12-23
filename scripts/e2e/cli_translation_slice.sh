#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=cli_translation_slice` (P2-011, REQ
# CLT-002, CLT-003, CLT-004, CLT-005, API-008). Mirrors the standalone security
# wrappers (local_sessions.sh, api_keys.sh): build the CLI workflow adapter and
# run the registered "cli_translation_slice" suite from
# conformance.SuiteManifest, which executes the public client package
# (api/client) — the same code cmd/i18nctl drives — against the real P2-009
# canonical translation HTTP surface over real HTTP with real API-key
# credentials, real grants, and the real API-008 idempotency primitive:
# API-key authentication, the translation CRUD lifecycle with the
# missing-versus-empty distinction, ULID write idempotency (replay,
# payload-mismatch 409, recorded-conflict replay), the expiry 410 boundary,
# stable JSON/NDJSON shapes, deterministic exit-code mapping, and automatic
# cursor pagination — under both required backend legs, writing the common
# verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a node runtime and a
# suites.tsv manifest that this repository does not provide, whereas every
# working suite wrapper here is a self-contained bash script that builds a Go
# adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-cli_translation_slice}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "cli_translation_slice" ]]; then
  echo "error: cli_translation_slice wrapper expected suite cli_translation_slice, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/e2e-cli_translation_slice.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
