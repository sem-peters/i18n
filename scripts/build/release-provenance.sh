#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "usage: $0 source-manifest ROOT OUTPUT | docker-check DOCKERFILE OUTPUT | docker-resolve PROVENANCE_FILE" >&2
  exit 2
}

[[ "$#" -ge 1 ]] || usage
mode="$1"
test_tmp="${TMPDIR:-/tmp/opencode}"
mkdir -p "$test_tmp"
work="$(mktemp -d "$test_tmp/i18n-release-provenance.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT

require_regular_file() {
  local path="$1"
  if [[ ! -f "$path" || -L "$path" ]]; then
    echo "error: provenance input is missing or not a regular file: $path" >&2
    return 1
  fi
}

source_manifest() {
  local root="$1"
  local output="$2"
  local path file
  local -a files

  root="$(cd "$root" && pwd)"
  cd "$root"
  require_regular_file "$root/go.mod"
  require_regular_file "$root/go.sum"
  require_regular_file "$root/LICENSE"
  require_regular_file "$root/Makefile"

  : > "$work/files.zero"
  for path in go.mod go.sum LICENSE Makefile; do
    printf '%s\0' "$path" >> "$work/files.zero"
  done
  if [[ -e "$root/NOTICE" ]]; then
    require_regular_file "$root/NOTICE"
    printf '%s\0' NOTICE >> "$work/files.zero"
  fi

  # This is the release-input source tree, not a hash of caches, generated web
  # output, local reports, VCS metadata, or release artifacts. Generated SPA
  # files under cmd/server/spa/dist are inputs to Go builds and are included.
  find cmd internal scripts/build -type f -print0 >> "$work/files.zero"
  find web \
    \( -path web/node_modules -o -path web/dist \
      -o -path web/.license-report.json -o -name '*.tsbuildinfo' \) -prune \
    -o -type f -print0 >> "$work/files.zero"

  local nonregular
  nonregular="$(find cmd internal scripts/build \
    \( -type l -o \( ! -type d ! -type f \) \) -print -quit)"
  if [[ -n "$nonregular" ]]; then
    echo "error: release source input is not a regular file or directory: $nonregular" >&2
    return 1
  fi
  nonregular="$(find web \
    \( -path web/node_modules -o -path web/dist \
      -o -path web/.license-report.json -o -name '*.tsbuildinfo' \) -prune \
    -o \( -type l -o \( ! -type d ! -type f \) \) -print -quit)"
  if [[ -n "$nonregular" ]]; then
    echo "error: web source input is not a regular file or directory: $nonregular" >&2
    return 1
  fi

  (cd "$root" && LC_ALL=C sort -z -u "$work/files.zero" > "$work/files.sorted")
  mapfile -d '' -t files < "$work/files.sorted"
  if [[ "${#files[@]}" -eq 0 ]]; then
    echo "error: release source input list is empty" >&2
    return 1
  fi
  for file in "${files[@]}"; do
    if [[ "$file" == *$'\n'* || "$file" == *$'\r'* ]]; then
      echo "error: release source filename contains a newline or carriage return" >&2
      return 1
    fi
    require_regular_file "$root/$file"
  done

  (cd "$root" && sha256sum -- "${files[@]}") > "$work/source-manifest.txt"
  cp "$work/source-manifest.txt" "$output"
  printf 'source inputs hashed: %d\n' "${#files[@]}"
}

validate_pinned_reference() {
  local reference="$1"
  local digest
  if [[ "$reference" == *"\$\{"* || "$reference" != *@sha256:* ]]; then
    echo "error: provenance blocker: active Docker reference is mutable or dynamic: $reference" >&2
    return 1
  fi
  digest="${reference##*@}"
  if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
    echo "error: provenance blocker: invalid Docker digest in reference: $reference" >&2
    return 1
  fi
}

docker_check() {
  local dockerfile="$1"
  local output="$2"
  local line trimmed reference stage
  local -a fields
  local base_count=0 syntax_count=0 index

  require_regular_file "$dockerfile"
  : > "$work/docker-provenance.txt"
  while IFS= read -r line || [[ -n "$line" ]]; do
    trimmed="${line#"${line%%[![:space:]]*}"}"
    if [[ "$trimmed" == '# syntax='* ]]; then
      reference="${trimmed#\# syntax=}"
      validate_pinned_reference "$reference"
      printf 'syntax\t-\t%s\t%s\tnot_resolved\n' \
        "$reference" "${reference##*@}" >> "$work/docker-provenance.txt"
      syntax_count=$((syntax_count + 1))
      continue
    fi
    if [[ "$trimmed" != FROM\ * ]]; then
      continue
    fi
    read -r -a fields <<< "$trimmed"
    index=1
    while [[ "$index" -lt "${#fields[@]}" && "${fields[$index]}" == --* ]]; do
      index=$((index + 1))
    done
    if [[ "$index" -ge "${#fields[@]}" ]]; then
      echo "error: provenance blocker: cannot parse active FROM instruction: $line" >&2
      return 1
    fi
    reference="${fields[$index]}"
    validate_pinned_reference "$reference"
    base_count=$((base_count + 1))
    stage="stage-$base_count"
    for ((index = index + 1; index < ${#fields[@]} - 1; index++)); do
      if [[ "${fields[$index]}" == "AS" ]]; then
        stage="${fields[$((index + 1))]}"
        break
      fi
    done
    printf 'base\t%s\t%s\t%s\tnot_resolved\n' \
      "$stage" "$reference" "${reference##*@}" >> "$work/docker-provenance.txt"
  done < "$dockerfile"

  if [[ "$syntax_count" -ne 1 || "$base_count" -eq 0 ]]; then
    echo "error: provenance blocker: Dockerfile must have one pinned syntax reference and at least one pinned base image" >&2
    return 1
  fi
  cp "$work/docker-provenance.txt" "$output"
}

docker_resolve() {
  local input="$1"
  local kind stage reference expected previous
  local resolved method registry_error local_error
  local -A methods=()

  require_regular_file "$input"
  : > "$work/resolved.txt"
  while IFS=$'\t' read -r kind stage reference expected previous; do
    if [[ -z "${methods[$reference]+present}" ]]; then
      registry_error="$work/registry-error"
      local_error="$work/local-error"
      if resolved="$(docker buildx imagetools inspect "$reference" --format '{{.Manifest.Digest}}' 2> "$registry_error")" &&
        [[ "$resolved" =~ ^sha256:[0-9a-f]{64}$ ]]; then
        method="verified_registry"
      else
        local_error="$work/local-error"
        if resolved="$(docker image inspect "$reference" --format '{{range .RepoDigests}}{{println .}}{{end}}' 2> "$local_error")" &&
          grep -Fq "$expected" <<< "$resolved"; then
          resolved="$expected"
          method="verified_local"
          echo "warning: registry inspection failed for $reference; using matching local RepoDigests evidence" >&2
        else
          echo "error: provenance blocker: cannot resolve pinned Docker reference $reference (expected $expected); registry and local inspection failed; no release was produced" >&2
          cat "$registry_error" "$local_error" >&2
          return 1
        fi
      fi
      if [[ "$resolved" != "$expected" ]]; then
        echo "error: provenance blocker: $reference resolved to $resolved, expected pinned digest $expected; no release was produced" >&2
        return 1
      fi
      methods["$reference"]="$method"
    fi
    printf '%s\t%s\t%s\t%s\t%s\n' \
      "$kind" "$stage" "$reference" "$expected" "${methods[$reference]}" >> "$work/resolved.txt"
  done < "$input"

  if [[ ! -s "$work/resolved.txt" ]]; then
    echo "error: provenance blocker: Docker provenance file is empty" >&2
    return 1
  fi
  cp "$work/resolved.txt" "$input"
}

case "$mode" in
  source-manifest)
    [[ "$#" -eq 3 ]] || usage
    source_manifest "$2" "$3"
    ;;
  docker-check)
    [[ "$#" -eq 3 ]] || usage
    docker_check "$2" "$3"
    ;;
  docker-resolve)
    [[ "$#" -eq 2 ]] || usage
    docker_resolve "$2"
    ;;
  *)
    usage
    ;;
esac
