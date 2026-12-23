#!/usr/bin/env bash
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir/api/openapi/v1"
npm_cache="${I18N_NPM_CACHE:-$root_dir/.tmp/tools/npm-cache}"
npm exec --cache "$npm_cache" --yes \
  --package=@stoplight/spectral-cli@6.17.1 \
  --package=@stoplight/spectral-rulesets@1.23.1 \
  -- spectral lint --fail-severity=warn --format json --ruleset spectral.yaml openapi.json
