#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

mode="${1:-import}"
if [[ $# -gt 1 ]]; then
  echo "usage: go-packages.sh [--relative|--go-files]" >&2
  exit 2
fi
case "$mode" in
  import|--relative|--go-files) ;;
  *)
    echo "usage: go-packages.sh [--relative|--go-files]" >&2
    exit 2
    ;;
esac

patterns=()
if compgen -G '*.go' > /dev/null; then
  patterns+=(.)
fi
for directory in */; do
  directory="${directory%/}"
  case "$directory" in
    web|node_modules)
      continue
      ;;
  esac
  if find "$directory" -type f -name '*.go' -print -quit | grep -q .; then
    patterns+=("./$directory/...")
  fi
done

if [[ ${#patterns[@]} -eq 0 ]]; then
  echo "error: no first-party Go packages found" >&2
  exit 1
fi

case "$mode" in
  import)
    go list "${patterns[@]}"
    ;;
  --relative)
    go list "${patterns[@]}" | sed \
      -e 's|^github.com/sempeters/i18n$|.|' \
      -e 's|^github.com/sempeters/i18n/|./|'
    ;;
  --go-files)
    go list -f '{{.Dir}}' "${patterns[@]}" | sort -u | while IFS= read -r directory; do
      find "$directory" -maxdepth 1 -type f -name '*.go' -print
    done | sort -u
    ;;
esac
