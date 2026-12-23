#!/usr/bin/env bash
set -euo pipefail
shopt -s nullglob

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
release="$repo/scripts/build/release.sh"
test_tmp="${TMPDIR:-/tmp/opencode}"
mkdir -p "$test_tmp"
work="$(mktemp -d "$test_tmp/i18n-release-stabilization.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT
stub_bin="$work/bin"
mkdir -p "$stub_bin"

cat > "$stub_bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == run && "${2:-}" == ./scripts/build && "${3:-}" == -check ]]; then
  exit 0
fi
if [[ "${1:-}" == run && "${2:-}" == ./scripts/build && "${3:-}" == -list ]]; then
  group="${4:-}"
  if [[ "${FAIL_GROUP:-}" == "$group" ]]; then
    echo "simulated $group target-list failure" >&2
    exit 42
  fi
  if [[ "${EMPTY_GROUP:-}" == "$group" ]]; then
    exit 0
  fi
  case "$group" in
    server|containers) targets=$'linux/amd64\nlinux/arm64' ;;
    cli) targets=$'linux/amd64\nlinux/arm64\ndarwin/amd64\ndarwin/arm64\nwindows/amd64' ;;
    *) exit 98 ;;
  esac
  if [[ "${SHORT_GROUP:-}" == "$group" ]]; then
    targets="${targets%%$'\n'*}"
  fi
  if [[ "${WRONG_GROUP:-}" == "$group" ]]; then
    targets="${targets/linux\/amd64/plan9\/amd64}"
  fi
  printf '%s\n' "$targets"
  exit 0
fi
if [[ "${1:-}" == build ]]; then
  if [[ "${FAIL_TARGET:-}" == "${GOOS:-}/${GOARCH:-}" ]]; then
    echo "simulated build failure for ${GOOS:-}/${GOARCH:-}" >&2
    exit 43
  fi
  output=""
  while [[ "$#" -gt 0 ]]; do
    if [[ "$1" == -o ]]; then
      output="$2"
      shift 2
    else
      shift
    fi
  done
  [[ -n "$output" ]] || exit 97
  if [[ "${INJECT_UNLISTED:-0}" == 1 ]]; then
    printf 'unlisted\n' > "$(dirname "$output")/unlisted.txt"
  fi
  printf '%s/%s\n' "${GOOS:-}" "${GOARCH:-}" > "$output"
  exit 0
fi
if [[ "${1:-}" == version && "${2:-}" == -m ]]; then
  target="$(cat "$3")"
  goos="${target%/*}"
  goarch="${target#*/}"
  if [[ "${BAD_METADATA:-0}" == 1 ]]; then
    goos=plan9
  fi
  printf 'fake: go1.27.5\n\tbuild\tGOOS=%s\n\tbuild\tGOARCH=%s\n' "$goos" "$goarch"
  exit 0
fi
echo "unexpected go invocation: $*" >&2
exit 99
EOF
chmod +x "$stub_bin/go"

status=0
log=""
run_release() {
  local output="$1"
  shift
  log="$work/command.log"
  set +e
  env PATH="$stub_bin:$PATH" VERSION=1.0.0 OUTPUT_DIR="$output" SKIP_CONTAINERS=1 \
    "$@" bash "$release" > "$log" 2>&1
  status=$?
  set -e
}

fail() {
  echo "FAIL: $*" >&2
  if [[ -n "$log" && -f "$log" ]]; then
    cat "$log" >&2
  fi
  exit 1
}

assert_previous_output() {
  local output="$1"
  [[ "$(cat "$output/sentinel")" == previous ]] || fail "previous sentinel changed in $output"
  [[ "$(cat "$output/artifacts.txt")" == previous-manifest ]] || fail "previous manifest changed in $output"
}

for group in server cli containers; do
  for mode in FAIL_GROUP EMPTY_GROUP SHORT_GROUP WRONG_GROUP; do
    name="${mode}-${group}"
    output="$work/$name"
    mkdir -p "$output"
    printf 'previous\n' > "$output/sentinel"
    printf 'previous-manifest\n' > "$output/artifacts.txt"
    run_release "$output" "$mode=$group"
    [[ "$status" -ne 0 ]] || fail "$mode=$group unexpectedly succeeded"
    if [[ "$mode" == FAIL_GROUP && "$status" -ne 42 ]]; then
      fail "$mode=$group returned $status instead of 42"
    fi
    assert_previous_output "$output"
  done
done

output="$work/success"
mkdir -p "$output/stale-directory"
printf 'stale\n' > "$output/stale.tar"
printf 'stale\n' > "$output/stale-directory/old.txt"
run_release "$output"
[[ "$status" -eq 0 ]] || fail "staged binary release failed"
[[ ! -e "$output/stale.tar" && ! -e "$output/stale-directory" ]] || fail "stale output survived publication"
[[ "$(wc -l < "$output/artifacts.txt")" -eq 7 ]] || fail "binary artifact manifest does not contain seven entries"
[[ "$(wc -l < "$output/platforms.txt")" -eq 7 ]] || fail "platform manifest does not contain seven entries"
[[ "$(find "$output" -type f | wc -l)" -eq 16 ]] || fail "binary release does not contain exactly sixteen files"
while IFS= read -r artifact; do
  (cd "$output" && sha256sum --check --strict "$artifact.sha256" >/dev/null) || fail "checksum failed for $artifact"
  grep -Fqx "$artifact"$'\t'"$(case "$artifact" in
    *linux_amd64*) printf 'linux/amd64' ;;
    *linux_arm64*) printf 'linux/arm64' ;;
    *darwin_amd64*) printf 'darwin/amd64' ;;
    *darwin_arm64*) printf 'darwin/arm64' ;;
    *windows_amd64*) printf 'windows/amd64' ;;
  esac)" "$output/platforms.txt" >/dev/null || fail "platform metadata missing for $artifact"
done < "$output/artifacts.txt"

for name in build-failure bad-metadata unlisted-file; do
  output="$work/$name"
  mkdir -p "$output"
  printf 'previous\n' > "$output/sentinel"
  printf 'previous-manifest\n' > "$output/artifacts.txt"
  case "$name" in
    build-failure) run_release "$output" FAIL_TARGET=darwin/amd64 ;;
    bad-metadata) run_release "$output" BAD_METADATA=1 ;;
    unlisted-file) run_release "$output" INJECT_UNLISTED=1 ;;
  esac
  [[ "$status" -ne 0 ]] || fail "$name unexpectedly succeeded"
  assert_previous_output "$output"
  [[ ! -e "$output/i18n-server_1.0.0_linux_amd64" ]] || fail "$name published a partial artifact"
  leftovers=("$work/.${name}.staging."* "$work/.${name}.previous."*)
  [[ "${#leftovers[@]}" -eq 0 ]] || fail "$name left staging or backup directories"
done

leftovers=("$work/.success.staging."* "$work/.success.previous."*)
[[ "${#leftovers[@]}" -eq 0 ]] || fail "successful publication left staging or backup directories"
printf 'PASS: 12 target-list rejections; exact seven-artifact publication; stale removal; checksum/platform checks; previous-output preservation on build, metadata, and unlisted-file failures\n'
