#!/usr/bin/env bash
set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
target="${1:-linux/arm64}"
test_tmp="${TMPDIR:-/tmp/opencode}"
mkdir -p "$test_tmp"
work="$(mktemp -d "$test_tmp/i18n-docker-context.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT
context="$work/context"
archive="$work/i18n-server.tar"
mkdir -p "$context/web"

cp "$repo/go.mod" "$repo/go.sum" "$context/"
cp -a "$repo/cmd" "$context/cmd"
cp -a "$repo/internal" "$context/internal"
rm -rf "$context/cmd/server/spa/dist"
cp "$repo/web/package.json" "$repo/web/package-lock.json" \
  "$repo/web/index.html" "$repo/web/tsconfig.json" \
  "$repo/web/vite.config.ts" "$repo/web/vitest.config.ts" "$context/web/"
cp -a "$repo/web/spa" "$context/web/spa"

test ! -e "$context/web/dist"
test ! -e "$context/web/node_modules"
test ! -e "$context/cmd/server/spa/dist"
printf 'building target=%s with no checked-in SPA dist or node_modules\n' "$target"
docker buildx build \
  --file "$repo/scripts/build/Dockerfile" \
  --platform "$target" \
  --build-arg VERSION=0.0.0-stabilization \
  --output "type=docker,dest=$archive" \
  "$context"

manifest="$(tar -xOf "$archive" manifest.json)"
config="$(printf '%s\n' "$manifest" | sed -n 's/.*"Config"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
test -n "$config"
[[ "$config" != *$'\n'* ]]
config_json="$(tar -xOf "$archive" "$config")"
grep -Eq '"os"[[:space:]]*:[[:space:]]*"'"${target%/*}"'"' <<< "$config_json" >/dev/null
grep -Eq '"architecture"[[:space:]]*:[[:space:]]*"'"${target#*/}"'"' <<< "$config_json" >/dev/null
grep -Fq '"RepoTags":null' <<< "$manifest" >/dev/null
sha256sum "$archive"
printf 'PASS: minimal Docker context built %s with fresh SPA inputs, matching platform metadata, and no image tag\n' "$target"
