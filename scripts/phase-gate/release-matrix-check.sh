#!/usr/bin/env bash
set -euo pipefail
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
go run ./scripts/build -check

check_targets() {
  local group="$1"
  local expected_count="$2"
  shift 2
  local expected=("$@")
  local output
  local -a actual
  output="$(go run ./scripts/build -list "$group")"
  mapfile -t actual <<< "$output"
  if [[ "${#actual[@]}" -ne "$expected_count" ]]; then
    echo "error: $group target count ${#actual[@]}, want $expected_count" >&2
    return 1
  fi
  local index
  for index in "${!expected[@]}"; do
    if [[ "${actual[$index]}" != "${expected[$index]}" ]]; then
      echo "error: $group target ${actual[$index]} at index $index, want ${expected[$index]}" >&2
      return 1
    fi
  done
  printf '%s targets: %s\n' "$group" "${actual[*]}"
}

check_targets server 2 linux/amd64 linux/arm64
check_targets cli 5 linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
check_targets containers 2 linux/amd64 linux/arm64
