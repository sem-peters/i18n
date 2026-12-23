#!/usr/bin/env bash
set -euo pipefail

if [[ "$#" -ne 2 ]]; then
  echo "usage: $0 ROOT FRESH_MANIFEST_OUTPUT" >&2
  exit 2
fi

root="$(cd "$1" && pwd)"
manifest_output="$2"
test_tmp="${TMPDIR:-/tmp/opencode}"
mkdir -p "$test_tmp"
work="$(mktemp -d "$test_tmp/i18n-release-spa.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT

package_json="$root/web/package.json"
embedded_dist="$root/cmd/server/spa/dist"
if [[ ! -f "$package_json" || -L "$package_json" ]]; then
  echo "error: SPA freshness check requires a regular web/package.json" >&2
  exit 1
fi
if [[ ! -d "$embedded_dist" || -L "$embedded_dist" ]]; then
  echo "error: stale embedded SPA: cmd/server/spa/dist is missing or is not a regular directory; run npm --prefix web run build:embedded" >&2
  exit 1
fi

expected_node="$(sed -n 's/^[[:space:]]*"node"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$package_json")"
package_manager="$(sed -n 's/^[[:space:]]*"packageManager"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$package_json")"
if [[ -z "$expected_node" || "$expected_node" == *$'\n'* || "$package_manager" != npm@* ]]; then
  echo "error: cannot determine the exact Node/npm toolchain from web/package.json" >&2
  exit 1
fi
expected_npm="${package_manager#npm@}"
actual_node="$(node --version)"
actual_npm="$(npm --version)"
printf 'tool node: command=node --version actual=%s expected=v%s\n' "$actual_node" "$expected_node"
printf 'tool npm: command=npm --version actual=%s expected=%s\n' "$actual_npm" "$expected_npm"
if [[ "$actual_node" != "v$expected_node" || "$actual_npm" != "$expected_npm" ]]; then
  echo "error: SPA freshness build toolchain mismatch; use Node v$expected_node and npm $expected_npm" >&2
  exit 1
fi

mkdir -p "$work/cmd/server/spa"
printf 'command: tar -C %q --exclude=web/node_modules --exclude=web/e2e/node_modules --exclude=web/dist --exclude=web/.license-report.json -cf - web | tar -C %q -xf -\n' "$root" "$work"
tar -C "$root" \
  --exclude='web/node_modules' \
  --exclude='web/e2e/node_modules' \
  --exclude='web/dist' \
  --exclude='web/.license-report.json' \
  --exclude='web/*.tsbuildinfo' \
  -cf - web | tar -C "$work" -xf -

printf 'command: npm --prefix %q ci --no-audit --no-fund\n' "$work/web"
npm --prefix "$work/web" ci --no-audit --no-fund
printf 'command: npm --prefix %q run build:embedded\n' "$work/web"
npm --prefix "$work/web" run build:embedded

fresh_dist="$work/cmd/server/spa/dist"
if [[ ! -s "$fresh_dist/index.html" ]]; then
  echo "error: fresh isolated SPA build did not produce cmd/server/spa/dist/index.html" >&2
  exit 1
fi
if [[ ! -s "$embedded_dist/index.html" ]]; then
  echo "error: stale embedded SPA: cmd/server/spa/dist/index.html is missing or empty" >&2
  exit 1
fi

tree_manifest() {
  local directory="$1"
  local output="$2"
  local nonregular file
  nonregular="$(find "$directory" -mindepth 1 ! -type d ! -type f -print -quit)"
  if [[ -n "$nonregular" ]]; then
    echo "error: SPA output contains a non-regular entry: $nonregular" >&2
    return 1
  fi
  while IFS= read -r -d '' file; do
    if [[ "$file" == *$'\n'* || "$file" == *$'\r'* ]]; then
      echo "error: SPA output filename contains a newline or carriage return" >&2
      return 1
    fi
  done < <(find "$directory" -type f -print0)
  (cd "$directory" && find . -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum) > "$output"
}

tree_manifest "$embedded_dist" "$work/embedded.sha256"
tree_manifest "$fresh_dist" "$work/fresh.sha256"
if ! diff -u "$work/embedded.sha256" "$work/fresh.sha256"; then
  echo "error: stale embedded SPA: cmd/server/spa/dist differs from a fresh isolated npm ci && npm run build:embedded result; run npm --prefix web run build:embedded and retry; no release was produced" >&2
  exit 1
fi

if [[ ! -s "$work/fresh.sha256" ]]; then
  echo "error: fresh SPA output is empty" >&2
  exit 1
fi
cp "$work/fresh.sha256" "$manifest_output"
printf 'SPA freshness passed: embedded files and SHA-256 manifest match the fresh isolated build\n'
printf 'fresh manifest sha256: '
sha256sum "$work/fresh.sha256"
printf 'public_contract_acceptance=not_claimed (this check covers generated asset freshness only)\n'
