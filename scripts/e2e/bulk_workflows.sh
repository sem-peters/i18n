#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=bulk_workflows` (P3-007, REQ CLT-003,
# CLT-004, API-008). Provisions the Playwright driver (web/e2e) with a
# headless chromium under the project .tmp directory, builds the production
# SPA bundle (npm --prefix web run build:embedded — the same bytes the
# go:embed directive packages into the single release binary), then builds the
# CLI workflow adapter (cmd/clisuite) and runs the registered "bulk_workflows"
# suite from conformance.SuiteManifest. The suite drives both clients against
# the real production HTTP surface on both required backend legs: the public
# Go client (api/client) — the same code cmd/i18nctl drives — proves snapshot
# export with format selection, canonical stdin/file bulk upsert, automatic
# pagination, and machine-readable results; the production SPA bundle in real
# headless Chromium proves the same workflows through the SPA API client.
# Every write supplies a ULID idempotency key. The wrapper writes the common
# verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a suites.tsv manifest
# this repository does not provide, whereas every working suite wrapper here
# is a self-contained bash script that builds a Go adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bulk_workflows}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
npm_binary="${I18N_NPM:-npm}"

if [[ "$suite" != "bulk_workflows" ]]; then
  echo "error: bulk_workflows wrapper expected suite bulk_workflows, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"

# The bulk workflow suites include SPA cases that share web/node_modules,
# web/e2e/node_modules, and the generated bundle outputs (web/dist,
# cmd/server/spa/dist) with the other SPA wrappers. Serialize the whole
# provision+run section on the same shared lock (P2-010 round-1 MAJOR-7).
exec 9>"$root_dir/.tmp/spa-e2e.lock"
flock 9

work_dir="$(mktemp -d "$root_dir/.tmp/e2e-bulk_workflows.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

# 1. Provision the web dependencies and rebuild the embedded production bundle
#    so the driver always exercises the current web/spa sources (CLT-001).
"$npm_binary" --prefix web ci --no-audit --no-fund
"$npm_binary" --prefix web run build:embedded

# 2. Provision the Playwright driver and a headless chromium (project .tmp
#    browser cache unless the caller set PLAYWRIGHT_BROWSERS_PATH; exported so
#    the Go test legs and the driver inherit it).
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-$root_dir/.tmp/ms-playwright}"
"$npm_binary" --prefix web/e2e ci --no-audit --no-fund
"$npm_binary" --prefix web/e2e exec playwright install chromium

# 3. Build the adapter and run the registered suite on both backend legs.
"$go_binary" build -buildvcs=false -o "$work_dir/clisuite" ./cmd/clisuite
set +e
"$work_dir/clisuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
