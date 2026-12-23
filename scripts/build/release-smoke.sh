#!/usr/bin/env bash
set -euo pipefail

if [[ "$#" -ne 6 ]]; then
  echo "usage: $0 ARTIFACT TARGET server|cli|container VERSION LOG_FILE RESULT_FILE" >&2
  exit 2
fi

artifact="$1"
target="$2"
component="$3"
version="$4"
log_file="$5"
result_file="$6"
artifact_name="${artifact##*/}"
log_name="${log_file##*/}"
test_tmp="${TMPDIR:-/tmp/opencode}"
mkdir -p "$test_tmp"
work="$(mktemp -d "$test_tmp/i18n-release-smoke.XXXXXX")"

result_written=0
artifact_hash=""
current_mode="not_run"
current_load="not_applicable"
current_run="not_run"
current_reason="not_executed"
server_pid=""
container_name=""
container_started=0
image_loaded=0
image_existed=0
image_id=""
http_failure_reason="http_check_not_run"

sanitize() {
  tr '\t\r\n' '   '
}

write_result() {
  local reason
  reason="$(sanitize <<< "$current_reason")"
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$artifact_name" "$artifact_hash" "$target" "$component" \
    "$current_mode" "$current_load" "$current_run" \
    "$current_reason_status" "$log_name" "$reason" \
    > "$result_file.tmp.$$"
  mv "$result_file.tmp.$$" "$result_file"
  result_written=1
}

cleanup() {
  set +e
  if [[ -n "$server_pid" ]]; then
    kill -TERM "$server_pid" 2>/dev/null
    wait "$server_pid" 2>/dev/null
  fi
  if [[ "$container_started" -eq 1 && -n "$container_name" ]]; then
    echo "command: docker rm --force $container_name"
    docker rm --force "$container_name" 2>/dev/null
  fi
  if [[ "$image_loaded" -eq 1 && "$image_existed" -eq 0 && -n "$image_id" ]]; then
    echo "command: docker image rm $image_id # remove only the image added by this smoke"
    docker image rm "$image_id" 2>/dev/null
  fi
  rm -rf -- "$work"
}

on_exit() {
  local status=$?
  trap - EXIT
  set +e
  if [[ "$result_written" -eq 0 ]]; then
    current_reason_status="failed"
    current_reason="internal_error_exit_$status"
    write_result
    status=1
  fi
  cleanup
  exit "$status"
}
trap on_exit EXIT

complete() {
  [[ "$#" -eq 6 ]] || {
    echo "error: internal complete() argument count is $#, want 6" >&2
    exit 2
  }
  local status="$1"
  current_mode="$2"
  current_load="$3"
  current_run="$4"
  current_reason_status="$5"
  current_reason="$6"
  write_result
  printf 'smoke artifact=%s target=%s component=%s mode=%s load=%s run=%s status=%s reason=%s\n' \
    "$artifact_name" "$target" "$component" "$current_mode" \
    "$current_load" "$current_run" "$current_reason_status" "$current_reason"
  if [[ "$status" == "failed" ]]; then
    exit 1
  fi
  exit 0
}

if [[ ! -f "$artifact" || -L "$artifact" ]]; then
  echo "error: smoke artifact is missing or not a regular file: $artifact" >&2
  exit 1
fi
case "$component" in
  server|cli|container) ;;
  *)
    echo "error: unknown smoke component: $component" >&2
    exit 2
    ;;
esac
case "${SKIP_SMOKE:-0}" in
  0|1) ;;
  *)
    echo "error: SKIP_SMOKE must be 0 or 1" >&2
    exit 2
    ;;
esac

artifact_hash="$(sha256sum "$artifact")"
artifact_hash="${artifact_hash%% *}"
printf 'smoke artifact=%s\nsha256=%s\ntarget=%s\ncomponent=%s\nversion=%s\n' \
  "$artifact" "$artifact_hash" "$target" "$component" "$version"
printf 'public_contract_acceptance=not_claimed; CLI is scaffold-only and server readiness 503 is expected\n'

if [[ "${SKIP_SMOKE:-0}" == "1" ]]; then
  if [[ "$component" == "container" ]]; then
    complete not_run not_run not_run not_run not_run skipped_by_request_SKIP_SMOKE_1
  fi
  complete not_run not_run not_applicable not_run not_run skipped_by_request_SKIP_SMOKE_1
fi

host_goos=""
host_goarch=""
set_host_platform() {
  local system machine
  system="$(uname -s)"
  machine="$(uname -m)"
  case "$system" in
    Linux) host_goos=linux ;;
    Darwin) host_goos=darwin ;;
    MINGW*|MSYS*|CYGWIN*) host_goos=windows ;;
    *) host_goos="$system" ;;
  esac
  case "$machine" in
    x86_64|amd64) host_goarch=amd64 ;;
    aarch64|arm64) host_goarch=arm64 ;;
    *) host_goarch="$machine" ;;
  esac
}

run_hook() {
  local hook="${RELEASE_SMOKE_HOOK:-}"
  if [[ -z "$hook" ]]; then
    return 1
  fi
  if [[ ! -x "$hook" ]]; then
    echo "error: RELEASE_SMOKE_HOOK is not executable: $hook" >&2
    complete failed hook not_applicable failed failed hook_not_executable
  fi
  if [[ -z "${RELEASE_SMOKE_HOOK_DESCRIPTION:-}" ]]; then
    echo "error: RELEASE_SMOKE_HOOK_DESCRIPTION is required with RELEASE_SMOKE_HOOK" >&2
    complete failed hook not_applicable failed failed hook_description_required
  fi
  printf 'execution hook: %s\nhook description: %s\n' "$hook" "$RELEASE_SMOKE_HOOK_DESCRIPTION"
  printf 'command: %q %q %q %q %q\n' \
    "$hook" "$artifact" "$target" "$component" "$version"
  if "$hook" "$artifact" "$target" "$component" "$version"; then
    if [[ "$component" == "container" ]]; then
      complete passed hook passed passed passed custom_hook_passed_public_contract_not_claimed
    fi
    complete passed hook not_applicable passed passed custom_hook_passed_public_contract_not_claimed
  fi
  if [[ "$component" == "container" ]]; then
    complete failed hook failed failed failed custom_hook_failed
  fi
  complete failed hook not_applicable failed failed custom_hook_failed
}

verify_http_scaffold() {
  local base_url="$1"
  local pid="${2:-}"
  local body ready_code spa_code attempt
  http_failure_reason="liveness_failed"
  for ((attempt = 0; attempt < 50; attempt++)); do
    if body="$(curl --silent --show-error --fail --max-time 1 "$base_url/healthz" 2>/dev/null)"; then
      break
    fi
    body=""
    if [[ -n "$pid" ]] && ! kill -0 "$pid" 2>/dev/null; then
      break
    fi
    sleep 0.1
  done
  if [[ -z "$body" ]] ||
    ! grep -Fq '"status":"ok"' <<< "$body" ||
    ! grep -Fq "\"version\":\"$version\"" <<< "$body"; then
    echo "liveness response did not contain status=ok and the expected version: $body" >&2
    return 1
  fi
  printf 'liveness: passed (scaffold health only): %s\n' "$body"

  http_failure_reason="readiness_did_not_return_expected_503"
  if ! ready_code="$(curl --silent --show-error --max-time 2 \
    --output "$work/ready.json" --write-out '%{http_code}' "$base_url/readyz")"; then
    return 1
  fi
  if [[ "$ready_code" != "503" ]] ||
    ! grep -Fq '"status":"not_ready"' "$work/ready.json"; then
    echo "readiness returned HTTP $ready_code: $(cat "$work/ready.json")" >&2
    return 1
  fi
  printf 'readiness: expected scaffold 503 observed: %s\n' "$(cat "$work/ready.json")"

  http_failure_reason="embedded_spa_shell_failed"
  if ! spa_code="$(curl --silent --show-error --max-time 2 \
    --output "$work/spa.html" --write-out '%{http_code}' "$base_url/")"; then
    return 1
  fi
  if [[ "$spa_code" != "200" ]] ||
    ! grep -Fq '<div id="root"></div>' "$work/spa.html" ||
    ! grep -Fq '/assets/' "$work/spa.html"; then
    echo "SPA shell returned HTTP $spa_code or an invalid entry" >&2
    return 1
  fi
  printf 'embedded SPA shell: passed; this is not public-contract acceptance\n'
  return 0
}

run_binary() {
  local goos="${target%/*}"
  local goarch="${target#*/}"
  local output status qemu candidate machine port base_url
  local -a runner=()

  if [[ -n "${RELEASE_SMOKE_HOOK:-}" ]]; then
    run_hook
  fi
  set_host_platform
  if [[ "$target" == "$host_goos/$host_goarch" ]]; then
    current_mode="native"
  elif [[ "$goos" == "linux" ]]; then
    case "$goarch" in
      amd64) machine=x86_64 ;;
      arm64) machine=aarch64 ;;
      *) machine="$goarch" ;;
    esac
    qemu=""
    for candidate in "qemu-$machine-static" "qemu-$machine"; do
      if command -v "$candidate" >/dev/null 2>&1; then
        qemu="$(command -v "$candidate")"
        break
      fi
    done
    if [[ -z "$qemu" ]]; then
      complete not_run not_run not_applicable not_run not_run no_native_or_qemu_runner_for_target
    fi
    runner=("$qemu")
    current_mode="qemu"
    printf 'emulator: %s\n' "$qemu"
    "$qemu" --version 2>&1 || true
  else
    complete not_run not_run not_applicable not_run not_run no_native_or_configured_emulator_for_target
  fi

  if [[ "$component" == "cli" ]]; then
    printf 'command:'
    printf ' %q' "${runner[@]}" "$artifact" --version
    printf '\n'
    set +e
    output="$("${runner[@]}" "$artifact" --version 2>&1)"
    status=$?
    set -e
    printf '%s\n' "$output"
    if [[ "$status" -ne 0 || "$output" != "i18nctl $version" ]]; then
      complete failed "$current_mode" not_applicable failed failed cli_scaffold_version_check_failed
    fi
    complete passed "$current_mode" not_applicable passed passed cli_version_scaffold_only_public_contract_not_claimed
  fi

  if ! command -v curl >/dev/null 2>&1; then
    complete failed "$current_mode" not_applicable failed failed curl_required_for_server_smoke
  fi
  port="$(node -e 'const net=require("net");const server=net.createServer();server.listen(0,"127.0.0.1",()=>{console.log(server.address().port);server.close();});')"
  if [[ ! "$port" =~ ^[0-9]+$ ]]; then
    complete failed "$current_mode" not_applicable failed failed could_not_allocate_smoke_port
  fi
  base_url="http://127.0.0.1:$port"
  printf 'command: I18N_HTTP_ADDR=127.0.0.1:%s' "$port"
  printf ' %q' "${runner[@]}" "$artifact"
  printf '\n'
  I18N_HTTP_ADDR="127.0.0.1:$port" "${runner[@]}" "$artifact" &
  server_pid=$!
  if ! verify_http_scaffold "$base_url" "$server_pid"; then
    complete failed "$current_mode" not_applicable failed failed "$http_failure_reason"
  fi
  complete passed "$current_mode" not_applicable passed passed http_scaffold_only_readiness_503_expected_public_contract_not_claimed
}

run_container() {
  local manifest config_list config_path config_base mapping port base_url
  local docker_os docker_arch docker_info name container_id
  if [[ -n "${RELEASE_SMOKE_HOOK:-}" ]]; then
    run_hook
  fi
  if ! command -v docker >/dev/null 2>&1; then
    complete failed not_run failed not_run failed docker_required_for_container_load_smoke
  fi

  if ! manifest="$(tar -xOf "$artifact" manifest.json 2>/dev/null)"; then
    complete failed not_run failed not_run failed container_manifest_missing
  fi
  config_list="$(printf '%s\n' "$manifest" | sed -n 's/.*"Config"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
  if [[ -z "$config_list" || "$config_list" == *$'\n'* ]]; then
    complete failed not_run failed not_run failed container_must_have_exactly_one_config
  fi
  config_path="$config_list"
  config_base="${config_path##*/}"
  if [[ ! "$config_base" =~ ^[0-9a-f]{64}\.json$ ]]; then
    complete failed not_run failed not_run failed container_config_name_is_not_an_image_id
  fi
  image_id="sha256:${config_base%.json}"
  if docker image inspect "$image_id" >/dev/null 2>&1; then
    image_existed=1
  else
    image_existed=0
  fi
  printf 'command: docker load --input %q\n' "$artifact"
  if ! docker load --input "$artifact"; then
    complete failed not_run failed not_run failed disposable_container_load_failed
  fi
  image_loaded=1
  current_load="passed"
  echo "container load: passed image=$image_id preexisting=$image_existed"

  if ! docker_info="$(docker info --format '{{.OSType}} {{.Architecture}}')"; then
    complete failed not_run passed failed failed docker_platform_inspection_failed
  fi
  if ! read -r docker_os docker_arch <<< "$docker_info"; then
    complete failed not_run passed failed failed docker_platform_inspection_failed
  fi
  case "$docker_arch" in
    x86_64|amd64) docker_arch=amd64 ;;
    aarch64|arm64) docker_arch=arm64 ;;
  esac
  if [[ "$target" != "$docker_os/$docker_arch" ]]; then
    complete not_run not_run passed not_run not_run container_load_passed_run_not_run_no_native_runtime_or_hook
  fi
  current_mode="native"
  if ! command -v curl >/dev/null 2>&1; then
    complete failed native passed failed failed curl_required_for_container_run_smoke
  fi

  name="i18n-release-smoke-$$-$RANDOM"
  printf 'command: docker run --detach --rm --name %q --publish 127.0.0.1::8080 %q\n' "$name" "$image_id"
  if ! container_id="$(docker run --detach --rm --name "$name" --publish 127.0.0.1::8080 "$image_id")"; then
    complete failed native passed failed failed disposable_container_run_failed
  fi
  container_name="$name"
  container_started=1
  printf 'container id: %s\n' "$container_id"
  if ! mapping="$(docker port "$container_name" 8080/tcp)"; then
    complete failed native passed failed failed docker_port_inspection_failed
  fi
  if [[ "$mapping" == *$'\n'* ]]; then
    complete failed native passed failed failed ambiguous_docker_port_mapping
  fi
  port="${mapping##*:}"
  if [[ ! "$port" =~ ^[0-9]+$ ]]; then
    complete failed native passed failed failed invalid_docker_port_mapping
  fi
  base_url="http://127.0.0.1:$port"
  if ! verify_http_scaffold "$base_url"; then
    complete failed native passed failed failed "$http_failure_reason"
  fi
  complete passed native passed passed passed disposable_container_http_scaffold_only_readiness_503_expected_public_contract_not_claimed
}

case "$component" in
  server|cli) run_binary ;;
  container) run_container ;;
esac
