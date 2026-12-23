#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=bulk_workflows_idempotency` (P3-007,
# REQ API-008, CLT-004). Provisions the Playwright driver (web/e2e) with a
# headless chromium under the project .tmp directory, builds the production
# SPA bundle, then builds the CLI workflow adapter (cmd/clisuite) and runs the
# registered "bulk_workflows_idempotency" suite from
# conformance.SuiteManifest. The suite is the idempotency-focused view of the
# bulk workflows: through both the public Go client (api/client) and the
# production SPA bundle in real headless Chromium, it proves the API-008
# four-case rendering for the P3-005 bulk upsert endpoint — first-execution
# success, replay after an unknown-outcome retry (no duplicate write),
# payload-mismatch 409, and the retention-expiry 410 boundary with no
# re-execution — on both required backend legs, writing the common
# verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a suites.tsv manifest
# this repository does not provide, whereas every working suite wrapper here
# is a self-contained bash script that builds a Go adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bulk_workflows_idempotency}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
npm_binary="${I18N_NPM:-npm}"

if [[ "$suite" != "bulk_workflows_idempotency" ]]; then
  echo "error: bulk_workflows_idempotency wrapper expected suite bulk_workflows_idempotency, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"

# Serialize on the shared SPA e2e lock (P2-010 round-1 MAJOR-7): the suite
# includes SPA cases that share node_modules and the generated bundle.
exec 9>"$root_dir/.tmp/spa-e2e.lock"
flock 9

work_dir="$(mktemp -d "$root_dir/.tmp/e2e-bulk_workflows_idempotency.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

# 1. Provision the web dependencies and rebuild the embedded production bundle.
"$npm_binary" --prefix web ci --no-audit --no-fund
"$npm_binary" --prefix web run build:embedded

# 2. Provision the Playwright driver and a headless chromium.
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
