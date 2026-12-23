#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make e2e SUITE=spa_translation_slice` (P2-010, REQ
# CLT-001, CLT-003, CLT-006, API-008). Builds the production SPA bundle
# (npm --prefix web run build:embedded — the same bytes the go:embed directive
# packages into the single release binary), provisions the Playwright driver
# (web/e2e) with a headless chromium under the project .tmp directory, then
# builds the SPA workflow adapter (cmd/spasuite) and runs the registered
# "spa_translation_slice" suite from conformance.SuiteManifest. The suite
# drives the real bundle in real Chromium against the real production HTTP
# surface (session-cookie login, CSRF-bound mutations, the P2-009 translation
# endpoints and P2-014 structure endpoints) over real HTTP on both required
# backend legs, and writes the common verification envelope with kind "e2e".
#
# The wrapper is deliberately standalone (it does not source
# scripts/e2e/common.sh): that shared framework requires a suites.tsv manifest
# this repository does not provide, whereas every working suite wrapper here
# is a self-contained bash script that builds a Go adapter.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-spa_translation_slice}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"
npm_binary="${I18N_NPM:-npm}"

if [[ "$suite" != "spa_translation_slice" ]]; then
  echo "error: spa_translation_slice wrapper expected suite spa_translation_slice, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"

# P2-010 round-1 MAJOR-7: the SPA wrappers share web/node_modules,
# web/e2e/node_modules, and the generated bundle outputs (web/dist,
# cmd/server/spa/dist), and `npm ci` DELETES and reinstalls node_modules.
# Concurrent wrappers therefore corrupt each other (a real false failure was
# observed during review). Serialize the whole provision+run section of every
# SPA wrapper on one shared lock; the lock releases when the process exits.
exec 9>"$root_dir/.tmp/spa-e2e.lock"
flock 9

work_dir="$(mktemp -d "$root_dir/.tmp/e2e-spa_translation_slice.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

# 1. Provision the web dependencies and rebuild the embedded production bundle
#    so the driver always exercises the current web/spa sources (CLT-001:
#    the single artifact serves the SPA and the API).
"$npm_binary" --prefix web ci --no-audit --no-fund
"$npm_binary" --prefix web run build:embedded

# 2. Provision the Playwright driver and a headless chromium. The browser
#    cache lives under the project .tmp directory (host FS) unless the caller
#    already set PLAYWRIGHT_BROWSERS_PATH; the variable is exported so the Go
#    test legs and the driver inherit it.
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-$root_dir/.tmp/ms-playwright}"
"$npm_binary" --prefix web/e2e ci --no-audit --no-fund
"$npm_binary" --prefix web/e2e exec playwright install chromium

# 3. Build the adapter and run the registered suite on both backend legs.
"$go_binary" build -buildvcs=false -o "$work_dir/spasuite" ./cmd/spasuite
set +e
"$work_dir/spasuite" -suite "$suite" -summary "$summary_file" -kind e2e
status=$?
set -e
exit "$status"
