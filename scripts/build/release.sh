#!/usr/bin/env bash
set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

if [[ -z "${VERSION:-}" ]]; then
  echo "error: VERSION is required (for example, VERSION=0.1.0)" >&2
  exit 2
fi
if [[ ! "$VERSION" =~ ^[0-9A-Za-z][0-9A-Za-z._-]*$ ]]; then
  echo "error: VERSION contains unsupported characters" >&2
  exit 2
fi
case "${SKIP_CONTAINERS:-0}" in
  0|1) ;;
  *)
    echo "error: SKIP_CONTAINERS must be 0 or 1" >&2
    exit 2
    ;;
esac

go run ./scripts/build -check

# Simple assignments preserve each producer's exit status under set -e. Capture
# every list before building so a failed matrix cannot publish a partial release.
server_target_output="$(go run ./scripts/build -list server)"
cli_target_output="$(go run ./scripts/build -list cli)"
container_target_output="$(go run ./scripts/build -list containers)"

loaded_targets=()
load_targets() {
  local group="$1"
  local output="$2"
  local expected_count="$3"
  local output_count index
  local -a expected_targets

  loaded_targets=()
  if [[ -z "$output" ]]; then
    echo "error: $group target list is empty" >&2
    return 1
  fi
  output_count="$(printf '%s\n' "$output" | wc -l)"
  if [[ "$output_count" -ne "$expected_count" ]]; then
    echo "error: $group target count is $output_count, want $expected_count" >&2
    return 1
  fi
  mapfile -t loaded_targets <<< "$output"
  if [[ "${#loaded_targets[@]}" -ne "$output_count" ]]; then
    echo "error: $group target array count is ${#loaded_targets[@]}, want $output_count" >&2
    return 1
  fi

  case "$group" in
    server|containers)
      expected_targets=("linux/amd64" "linux/arm64")
      ;;
    cli)
      expected_targets=("linux/amd64" "linux/arm64" "darwin/amd64" "darwin/arm64" "windows/amd64")
      ;;
    *)
      echo "error: unknown target group $group" >&2
      return 2
      ;;
  esac
  for index in "${!expected_targets[@]}"; do
    if [[ "${loaded_targets[$index]}" != "${expected_targets[$index]}" ]]; then
      echo "error: $group target ${loaded_targets[$index]!q} is unsupported or out of order; want ${expected_targets[$index]!q}" >&2
      return 1
    fi
  done
}

load_targets server "$server_target_output" 2
server_targets=("${loaded_targets[@]}")
load_targets cli "$cli_target_output" 5
cli_targets=("${loaded_targets[@]}")
load_targets containers "$container_target_output" 2
container_targets=("${loaded_targets[@]}")

output_dir="${OUTPUT_DIR:-$root_dir/.tmp/release/$VERSION}"
if [[ "$output_dir" != /* ]]; then
  output_dir="$root_dir/$output_dir"
fi
output_parent="$(dirname "$output_dir")"
output_name="$(basename "$output_dir")"
if [[ -z "$output_name" || "$output_name" == "." || "$output_name" == ".." || "$output_name" == "/" ]]; then
  echo "error: OUTPUT_DIR must name a release directory" >&2
  exit 2
fi
mkdir -p "$output_parent"
output_parent="$(cd "$output_parent" && pwd)"
output_dir="$output_parent/$output_name"
if [[ "$output_dir" == "/" || "$output_dir" == "$root_dir" ]]; then
  echo "error: OUTPUT_DIR must not replace the filesystem or repository root" >&2
  exit 2
fi
if [[ -L "$output_dir" || ( -e "$output_dir" && ! -d "$output_dir" ) ]]; then
  echo "error: OUTPUT_DIR exists but is not a regular directory" >&2
  exit 2
fi
if [[ -e "$output_dir" ]] && ! mv --help 2>&1 | grep -F -- '--exchange' >/dev/null; then
  echo "error: atomically replacing OUTPUT_DIR requires GNU mv with --exchange support" >&2
  exit 2
fi

staging_dir="$(mktemp -d "$output_parent/.${output_name}.staging.XXXXXX")"
cleanup() {
  local status=$?
  trap - EXIT
  set +e
  if [[ -n "$staging_dir" && -e "$staging_dir" ]]; then
    rm -rf -- "$staging_dir"
  fi
  exit "$status"
}
trap cleanup EXIT

artifacts_file="$staging_dir/artifacts.txt"
platforms_file="$staging_dir/platforms.txt"
artifacts=()
artifact_platforms=()
artifact_kinds=()

build_binary() {
  local kind="$1"
  local target="$2"
  local goos="${target%/*}"
  local goarch="${target#*/}"
  local package
  local output_name

  case "$kind" in
    server)
      package=./cmd/server
      output_name=i18n-server
      ;;
    cli)
      package=./cmd/i18nctl
      output_name=i18nctl
      ;;
    *)
      echo "error: unknown binary kind $kind" >&2
      return 2
      ;;
  esac

  local extension=""
  if [[ "$goos" == "windows" ]]; then
    extension=.exe
  fi
  local artifact="${output_name}_${VERSION}_${goos}_${goarch}${extension}"
  echo "building $artifact"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
    -buildvcs=false \
    -trimpath \
    -ldflags "-s -w -buildid= -X main.version=$VERSION" \
    -o "$staging_dir/$artifact" \
    "$package"
  (cd "$staging_dir" && sha256sum "$artifact" > "$artifact.sha256")
  artifacts+=("$artifact")
  artifact_platforms+=("$target")
  artifact_kinds+=("binary")
}

build_container() {
  local target="$1"
  local goos="${target%/*}"
  local goarch="${target#*/}"
  local artifact="i18n-server_${VERSION}_${goos}_${goarch}.tar"
  echo "building container $target as $artifact"
  docker buildx build \
    --file scripts/build/Dockerfile \
    --platform "$target" \
    --build-arg "VERSION=$VERSION" \
    --output "type=docker,dest=$staging_dir/$artifact" \
    .
  (cd "$staging_dir" && sha256sum "$artifact" > "$artifact.sha256")
  artifacts+=("$artifact")
  artifact_platforms+=("$target")
  artifact_kinds+=("container")
}

for target in "${server_targets[@]}"; do
  build_binary server "$target"
done
for target in "${cli_targets[@]}"; do
  build_binary cli "$target"
done

expected_artifact_count=7
if [[ "${SKIP_CONTAINERS:-0}" == "1" ]]; then
  echo "warning: container artifacts were skipped by request; this is not a full release" >&2
else
  expected_artifact_count=9
  if ! command -v docker >/dev/null 2>&1; then
    echo "error: docker is required for supported container artifacts" >&2
    exit 2
  fi
  if ! docker buildx version >/dev/null 2>&1; then
    echo "error: docker buildx is required for supported container artifacts" >&2
    exit 2
  fi
  for target in "${container_targets[@]}"; do
    build_container "$target"
  done
fi

verify_binary_platform() {
  local artifact="$1"
  local target="$2"
  local metadata
  if ! metadata="$(go version -m "$staging_dir/$artifact")"; then
    echo "error: cannot read Go platform metadata from $artifact" >&2
    return 1
  fi
  if ! grep -Fqx $'\tbuild\tGOOS='"${target%/*}" <<< "$metadata" ||
    ! grep -Fqx $'\tbuild\tGOARCH='"${target#*/}" <<< "$metadata"; then
    echo "error: $artifact Go platform metadata does not match $target" >&2
    return 1
  fi
}

verify_container_platform() {
  local artifact="$1"
  local target="$2"
  local goos="${target%/*}"
  local goarch="${target#*/}"
  local manifest config_list config config_json
  local os_pattern architecture_pattern
  if ! manifest="$(tar -xOf "$staging_dir/$artifact" manifest.json 2>/dev/null)"; then
    echo "error: $artifact has no Docker manifest.json" >&2
    return 1
  fi
  config_list="$(printf '%s\n' "$manifest" | sed -n 's/.*"Config"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
  if [[ -z "$config_list" || "$config_list" == *$'\n'* ]]; then
    echo "error: $artifact must contain exactly one Docker image config" >&2
    return 1
  fi
  config="$config_list"
  if [[ ! "$config" =~ ^[A-Za-z0-9][A-Za-z0-9._/-]*$ ]]; then
    echo "error: $artifact has an invalid Docker config path" >&2
    return 1
  fi
  if ! config_json="$(tar -xOf "$staging_dir/$artifact" "$config" 2>/dev/null)"; then
    echo "error: cannot read Docker image config from $artifact" >&2
    return 1
  fi
  os_pattern="\"os\"[[:space:]]*:[[:space:]]*\"${goos}\""
  architecture_pattern="\"architecture\"[[:space:]]*:[[:space:]]*\"${goarch}\""
  if ! grep -Eq "$os_pattern" <<< "$config_json" ||
    ! grep -Eq "$architecture_pattern" <<< "$config_json"; then
    echo "error: $artifact Docker platform metadata does not match $target" >&2
    return 1
  fi
}

verify_release() {
  local expected_count="$1"
  local index artifact target kind path name expected_checksum
  local expected_file_count=$((expected_count * 2 + 2))
  local -a checksum_lines entries
  local -A allowed=([artifacts.txt]=1 [platforms.txt]=1)

  if [[ "${#artifacts[@]}" -ne "$expected_count" ]]; then
    echo "error: built artifact count is ${#artifacts[@]}, want $expected_count" >&2
    return 1
  fi
  : > "$artifacts_file"
  : > "$platforms_file"

  for index in "${!artifacts[@]}"; do
    artifact="${artifacts[$index]}"
    target="${artifact_platforms[$index]}"
    kind="${artifact_kinds[$index]}"
    if [[ ! -f "$staging_dir/$artifact" || -L "$staging_dir/$artifact" || ! -s "$staging_dir/$artifact" ]]; then
      echo "error: missing or empty release artifact $artifact" >&2
      return 1
    fi
    if [[ ! -f "$staging_dir/$artifact.sha256" || -L "$staging_dir/$artifact.sha256" ]]; then
      echo "error: missing checksum for $artifact" >&2
      return 1
    fi
    checksum_lines=()
    mapfile -t checksum_lines < "$staging_dir/$artifact.sha256"
    expected_checksum="$(cd "$staging_dir" && sha256sum "$artifact")"
    if [[ "${#checksum_lines[@]}" -ne 1 || "${checksum_lines[0]}" != "$expected_checksum" ]]; then
      echo "error: checksum verification failed for $artifact" >&2
      return 1
    fi
    case "$kind" in
      binary) verify_binary_platform "$artifact" "$target" ;;
      container) verify_container_platform "$artifact" "$target" ;;
      *)
        echo "error: unknown artifact kind $kind" >&2
        return 1
        ;;
    esac
    allowed["$artifact"]=1
    allowed["$artifact.sha256"]=1
    printf '%s\n' "$artifact" >> "$artifacts_file"
    printf '%s\t%s\n' "$artifact" "$target" >> "$platforms_file"
    echo "verified $artifact ($target)"
  done

  shopt -s nullglob dotglob
  entries=("$staging_dir"/*)
  shopt -u nullglob dotglob
  if [[ "${#entries[@]}" -ne "$expected_file_count" ]]; then
    echo "error: staging file count is ${#entries[@]}, want $expected_file_count" >&2
    return 1
  fi
  for path in "${entries[@]}"; do
    name="${path##*/}"
    if [[ ! -f "$path" || -L "$path" || -z "${allowed[$name]+present}" ]]; then
      echo "error: unlisted or non-regular staging entry $name" >&2
      return 1
    fi
  done
}

verify_release "$expected_artifact_count"

if [[ -e "$output_dir" ]]; then
  # The sibling staging directory makes this a same-filesystem atomic exchange.
  # The previous output moves to the staging path only after the new path is live.
  mv --exchange -T -- "$staging_dir" "$output_dir"
  rm -rf -- "$staging_dir"
else
  mv -T -- "$staging_dir" "$output_dir"
fi
staging_dir=""
trap - EXIT

printf 'release artifacts written to %s; no artifact was published\n' "$output_dir"
