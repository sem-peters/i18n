#!/usr/bin/env bash
# Shared benchmark wrapper mechanics. This file is sourced, not executed.
# Native output is candidate evidence; only this wrapper publishes the working summary.

# shellcheck shell=bash

benchmark_temp_files=()
benchmark_last_temp=""

benchmark_make_temp() {
  local parent="$1"
  local prefix="$2"
  benchmark_last_temp="$(mktemp "$parent/$prefix.XXXXXXXX")"
  chmod 600 "$benchmark_last_temp"
  benchmark_temp_files+=("$benchmark_last_temp")
}

benchmark_cleanup_temp_files() {
  local file
  for file in "${benchmark_temp_files[@]}"; do
    rm -f -- "$file"
  done
  if [[ -n "${benchmark_checksum_tmp:-}" ]]; then
    rm -f -- "$benchmark_checksum_tmp"
  fi
}

benchmark_atomic_publish() {
  local source="$1"
  local destination="$2"
  local parent base
  if [[ -L "$destination" ]]; then
    echo "error: refusing to publish through symlink $destination" >&2
    return 2
  fi
  parent="$(dirname "$destination")"
  base="$(basename "$destination")"
  benchmark_make_temp "$parent" ".${base}.publish"
  local temporary="$benchmark_last_temp"
  cat -- "$source" > "$temporary"
  chmod 600 "$temporary"
  mv -f -- "$temporary" "$destination"
  chmod 600 "$destination"
}

benchmark_write_text_atomic() {
  local destination="$1"
  local value="$2"
  benchmark_make_temp "$(dirname "$destination")" ".$(basename "$destination").write"
  local temporary="$benchmark_last_temp"
  printf '%s\n' "$value" > "$temporary"
  chmod 600 "$temporary"
  mv -f -- "$temporary" "$destination"
  chmod 600 "$destination"
}

benchmark_absolute_path() {
  local value="$1"
  if [[ "$value" != /* ]]; then
    value="$root_dir/$value"
  fi
  printf '%s\n' "$value"
}

benchmark_portable_temp_parent() {
  if [[ -n "${TMPDIR:-}" ]]; then
    benchmark_absolute_path "$TMPDIR"
  elif [[ -d /tmp/opencode ]]; then
    printf '/tmp/opencode\n'
  else
    printf '/tmp\n'
  fi
}

benchmark_reserve_file() {
  local path="$1"
  if [[ -L "$path" || ( -e "$path" && ! -f "$path" ) ]]; then
    echo "error: refusing unsafe preexisting path $path" >&2
    return 2
  fi
  rm -f -- "$path"
  ( set -o noclobber; : > "$path" )
  chmod 600 "$path"
}

benchmark_reset_summary() {
  benchmark_reserve_file "$I18N_SUMMARY_FILE"
}

benchmark_write_run_identity() {
  BENCHMARK_IDENTITY_FILE="$run_identity_file" \
  BENCHMARK_RUN_ID="$benchmark_run_id" \
  BENCHMARK_NONCE="$benchmark_nonce" \
  BENCHMARK_SUITE="$expected_suite" \
  BENCHMARK_SUMMARY_FILE="$I18N_SUMMARY_FILE" \
  BENCHMARK_EVIDENCE_ROOT="$evidence_dir" \
  BENCHMARK_ARTIFACT_ROOT="$artifact_dir" \
  BENCHMARK_PATH_BASE="$path_resolution_base" \
  BENCHMARK_NATIVE_COMMAND_FILE="$evidence_dir/native-command.txt" \
  BENCHMARK_NATIVE_EXECUTION_FILE="$native_execution_file" \
  BENCHMARK_NATIVE_SUMMARY_CANDIDATE="$native_summary_candidate" \
  BENCHMARK_ADAPTER_SUMMARY_CANDIDATE="$adapter_summary_candidate" \
    node <<'NODE'
const fs = require('fs');
const path = require('path');
const file = process.env.BENCHMARK_IDENTITY_FILE;
const identity = {
  schemaVersion: 'i18n.benchmark-wrapper-run.v1',
  run_id: process.env.BENCHMARK_RUN_ID,
  nonce: process.env.BENCHMARK_NONCE,
  kind: 'benchmark',
  suite: process.env.BENCHMARK_SUITE,
  created_at: new Date().toISOString(),
  pid: process.pid,
  summary_path: process.env.BENCHMARK_SUMMARY_FILE,
  evidence_root: process.env.BENCHMARK_EVIDENCE_ROOT,
  artifact_root: process.env.BENCHMARK_ARTIFACT_ROOT,
  path_resolution_base: process.env.BENCHMARK_PATH_BASE,
  native_command_file: process.env.BENCHMARK_NATIVE_COMMAND_FILE,
  native_execution_file: process.env.BENCHMARK_NATIVE_EXECUTION_FILE,
  native_summary_candidate: process.env.BENCHMARK_NATIVE_SUMMARY_CANDIDATE,
  adapter_summary_candidate: process.env.BENCHMARK_ADAPTER_SUMMARY_CANDIDATE,
};
const temporary = path.join(path.dirname(file), `.run-identity.${process.pid}.${Date.now()}`);
try {
  fs.writeFileSync(temporary, JSON.stringify(identity, null, 2) + '\n', {mode: 0o600, flag: 'wx'});
  fs.renameSync(temporary, file);
  fs.chmodSync(file, 0o600);
} finally {
  try { fs.unlinkSync(temporary); } catch (error) { if (error.code !== 'ENOENT') throw error; }
}
NODE
}

benchmark_bind_fresh_summary() {
  local file="$1"
  local source="$2"
  BENCHMARK_SUMMARY_FILE="$file" \
  BENCHMARK_IDENTITY_FILE="$run_identity_file" \
  BENCHMARK_FRESH_MARKER="$evidence_dir/fresh-summary.json" \
  BENCHMARK_FRESH_SOURCE="$source" \
    node <<'NODE'
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const summaryPath = process.env.BENCHMARK_SUMMARY_FILE;
const identity = JSON.parse(fs.readFileSync(process.env.BENCHMARK_IDENTITY_FILE, 'utf8'));
const source = process.env.BENCHMARK_FRESH_SOURCE;
const stat = fs.lstatSync(summaryPath);
if (!stat.isFile() || stat.isSymbolicLink()) throw new Error('fresh summary is not a regular file');
const raw = fs.readFileSync(summaryPath);
if (raw.length === 0) throw new Error('fresh summary is empty');
const envelope = JSON.parse(raw.toString('utf8'));
const digest = crypto.createHash('sha256').update(raw).digest('hex');
function atomicWrite(file, data) {
  const temporary = path.join(path.dirname(file), `.${path.basename(file)}.${process.pid}.${Date.now()}.tmp`);
  try {
    fs.writeFileSync(temporary, data, {mode: 0o600, flag: 'wx'});
    fs.chmodSync(temporary, 0o600);
    fs.renameSync(temporary, file);
    fs.chmodSync(file, 0o600);
  } finally {
    try { fs.unlinkSync(temporary); } catch (error) { if (error.code !== 'ENOENT') throw error; }
  }
}
const rawCopy = path.join(identity.evidence_root, `fresh-${source}-summary.json`);
atomicWrite(rawCopy, raw);
const marker = {
  schemaVersion: 'i18n.benchmark-fresh-summary.v1', run_id: identity.run_id,
  source, observed_at: new Date().toISOString(), bytes: raw.length,
  sha256: digest, raw_copy: rawCopy,
};
atomicWrite(process.env.BENCHMARK_FRESH_MARKER, JSON.stringify(marker, null, 2) + '\n');
if (envelope.kind !== identity.kind) throw new Error(`wrong_kind: got ${JSON.stringify(envelope.kind)}, want ${identity.kind}`);
if (envelope.suite !== identity.suite) throw new Error(`wrong_suite: got ${JSON.stringify(envelope.suite)}, want ${identity.suite}`);

const secrets = [...new Set([
  process.env.I18N_CONFORMANCE_POSTGRES_DSN,
  process.env.I18N_POSTGRES_DSN,
  process.env.I18N_POSTGRES_URL,
  process.env.POSTGRES_DSN,
].filter(Boolean))];
function redactText(text) {
  let value = text;
  for (const secret of secrets) {
    value = value.split(secret).join('[REDACTED_POSTGRES_DSN]');
    const trimmed = secret.trim();
    if (trimmed && trimmed !== secret) value = value.split(trimmed).join('[REDACTED_POSTGRES_DSN]');
  }
  return value.replace(/[Pp][Oo][Ss][Tt][Gg][Rr][Ee][Ss](?:[Qq][Ll])?:\/\/[^\s"']+/g, '[REDACTED_POSTGRES_DSN]');
}
function visit(value) {
  if (typeof value === 'string') return redactText(value);
  if (Array.isArray(value)) return value.map(visit);
  if (!value || typeof value !== 'object') return value;
  for (const [key, child] of Object.entries(value)) value[key] = visit(child);
  if (typeof value.path === 'string' && (typeof value.sha256 === 'string' || typeof value.bytes === 'number') && typeof value.resolved_path !== 'string') {
    value.resolved_path = path.isAbsolute(value.path) ? path.normalize(value.path) : path.resolve(identity.path_resolution_base, value.path);
  }
  return value;
}
envelope.result = visit(envelope.result);
envelope.backends = visit(envelope.backends);
envelope.error = visit(envelope.error);
let result = envelope.result;
if (result === undefined || result === null) result = {};
else if (typeof result !== 'object' || Array.isArray(result)) result = {native_result: result};
result.wrapper = {
  ...identity,
  fresh_summary: true,
  fresh_summary_source: source,
  fresh_summary_sha256: digest,
  fresh_summary_raw_copy: rawCopy,
  summary_bound_at: new Date().toISOString(),
};
envelope.result = result;
atomicWrite(summaryPath, JSON.stringify(envelope) + '\n');
NODE
}

benchmark_require_bound_summary() {
  local file="${1:-$I18N_SUMMARY_FILE}"
  BENCHMARK_SUMMARY_FILE="$file" \
  BENCHMARK_IDENTITY_FILE="$run_identity_file" \
  BENCHMARK_FRESH_MARKER="$evidence_dir/fresh-summary.json" \
    node <<'NODE'
const fs = require('fs');
const envelope = JSON.parse(fs.readFileSync(process.env.BENCHMARK_SUMMARY_FILE, 'utf8'));
const identity = JSON.parse(fs.readFileSync(process.env.BENCHMARK_IDENTITY_FILE, 'utf8'));
const marker = JSON.parse(fs.readFileSync(process.env.BENCHMARK_FRESH_MARKER, 'utf8'));
const wrapper = envelope.result && envelope.result.wrapper;
if (!wrapper || wrapper.run_id !== identity.run_id || wrapper.fresh_summary !== true) throw new Error(`summary is not bound to run ${identity.run_id}`);
if (envelope.kind !== identity.kind || envelope.suite !== identity.suite || marker.run_id !== identity.run_id || marker.sha256 !== wrapper.fresh_summary_sha256) throw new Error(`summary freshness/identity mismatch for run ${identity.run_id}`);
NODE
}

benchmark_emit_common() {
  local status="$1"
  local code="$2"
  local message="$3"
  benchmark_make_temp "$evidence_dir" "emission"
  local candidate="$benchmark_last_temp"
  BENCHMARK_CANDIDATE="$candidate" BENCHMARK_STATUS="$status" \
  BENCHMARK_SUITE="$expected_suite" BENCHMARK_CODE="$code" BENCHMARK_MESSAGE="$message" \
  BENCHMARK_STARTED_AT="${started_at:-}" BENCHMARK_FINISHED_AT="${finished_at:-}" \
    node <<'NODE'
const fs = require('fs');
const now = new Date().toISOString();
const started = process.env.BENCHMARK_STARTED_AT ? new Date(process.env.BENCHMARK_STARTED_AT).toISOString() : now;
const finished = process.env.BENCHMARK_FINISHED_AT ? new Date(process.env.BENCHMARK_FINISHED_AT).toISOString() : now;
const envelope = {
  schemaVersion: 'i18n.verification-result.v1', kind: 'benchmark',
  suite: process.env.BENCHMARK_SUITE, status: process.env.BENCHMARK_STATUS,
  startedAt: started, finishedAt: finished < started ? started : finished,
  requirements: [], backends: [],
  result: {adapter: 'scripts/benchmark/common.sh/v1', acceptance_eligible: false, performance_status: 'not_measured', reference_evidence: false, blockers: [process.env.BENCHMARK_MESSAGE]},
  error: {code: process.env.BENCHMARK_CODE, message: process.env.BENCHMARK_MESSAGE},
};
fs.writeFileSync(process.env.BENCHMARK_CANDIDATE, JSON.stringify(envelope) + '\n', {mode: 0o600});
NODE
  benchmark_bind_fresh_summary "$candidate" wrapper_error || return $?
  benchmark_atomic_publish "$candidate" "$I18N_SUMMARY_FILE"
}

benchmark_publish_candidate() {
  local candidate="$1"
  benchmark_require_bound_summary "$candidate" || return $?
  benchmark_atomic_publish "$candidate" "$I18N_SUMMARY_FILE"
}

benchmark_emergency_failure() {
  local status="$1"
  local code="$2"
  local message="$3"
  local exit_code="$4"
  local parent
  parent="$(benchmark_portable_temp_parent)"
  mkdir -p "$parent"
  evidence_parent="$(mktemp -d "$parent/i18n-benchmark-error.XXXXXXXX")"
  chmod 700 "$evidence_parent"
  evidence_dir="$evidence_parent/run"
  artifact_dir="$evidence_dir/artifacts"
  artifact_parent="$evidence_dir"
  mkdir -p "$artifact_dir"
  chmod 700 "$evidence_dir" "$artifact_dir"
  benchmark_nonce="$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
  benchmark_run_id="${expected_suite}.${benchmark_nonce}.$$"
  I18N_SUMMARY_FILE="$evidence_dir/raw-summary.json"
  path_resolution_base="$evidence_dir"
  native_report="$evidence_dir/native-report.json"
  native_stdout="$evidence_dir/native-stdout.json"
  native_stderr="$evidence_dir/native-stderr.log"
  native_execution_file="$evidence_dir/native-execution.json"
  native_summary_candidate="$evidence_dir/native-summary.json"
  adapter_summary_candidate="$evidence_dir/adapter-candidate.json"
  run_identity_file="$evidence_dir/run-identity.json"
  benchmark_tmp_parent="$parent"
  benchmark_write_run_identity
  echo "error: $message" >&2
  echo "benchmark emergency evidence root: $evidence_dir" >&2
  benchmark_emit_common "$status" "$code" "$message" || true
  return "$exit_code"
}

benchmark_resolve_aliases() {
  local canonical="$1"
  shift
  local names=("$canonical" "$@")
  local name raw selected_name="" selected_raw=""
  benchmark_alias_value=""
  benchmark_alias_source=""
  for name in "${names[@]}"; do
    [[ -v "$name" ]] || continue
    raw="${!name}"
    if [[ -z "$selected_name" ]]; then
      selected_name="$name"
      selected_raw="$raw"
    elif [[ "$raw" != "$selected_raw" ]]; then
      echo "error: environment_alias_conflict: $selected_name and $name have differing raw values" >&2
      return 1
    fi
    if [[ "$name" != "$canonical" ]]; then
      echo "warning: deprecated_environment_alias: $name (canonical $canonical)" >&2
    fi
  done
  benchmark_alias_value="$selected_raw"
  benchmark_alias_source="$selected_name"
}

benchmark_validate_environment() {
  local name
  local -a allowed=(
    I18N_CONFORMANCE_SUMMARY_FILE I18N_SUMMARY_FILE
    I18N_CONFORMANCE_SUITE I18N_SUITE_SELECTOR I18N_SUITE_KIND
    I18N_CONFORMANCE_GO_BINARY I18N_GO
    I18N_EVIDENCE_DIR I18N_ARTIFACT_DIR
    I18N_CONFORMANCE_POSTGRES_DSN I18N_POSTGRES_DSN I18N_POSTGRES_URL POSTGRES_DSN
    I18N_CONFORMANCE_REQUIRE_POSTGRES I18N_REQUIRE_POSTGRES
    I18N_CONFORMANCE_BACKENDS I18N_CONFORMANCE_BACKEND I18N_CONFORMANCE_TEST_HELPER
    I18N_DATASET_HELPER I18N_DATASET_HELPER_RAND I18N_DATASET_FULL_VALIDATION
  )
  while IFS= read -r name; do
    [[ "$name" == I18N_* ]] || continue
    local allowed_name found=1
    for allowed_name in "${allowed[@]}"; do
      if [[ "$name" == "$allowed_name" ]]; then found=0; break; fi
    done
    if [[ "$found" -ne 0 ]]; then
      echo "error: unknown_environment_variable: $name" >&2
      return 1
    fi
  done < <(compgen -e)

  benchmark_resolve_aliases I18N_CONFORMANCE_SUMMARY_FILE I18N_SUMMARY_FILE || return $?
  local summary_value="$benchmark_alias_value"
  local summary_source="$benchmark_alias_source"
  benchmark_resolve_aliases I18N_CONFORMANCE_SUITE I18N_SUITE_SELECTOR || return $?
  local suite_value="$benchmark_alias_value"
  benchmark_resolve_aliases I18N_CONFORMANCE_GO_BINARY I18N_GO || return $?
  local go_value="$benchmark_alias_value"
  local go_source="$benchmark_alias_source"
  benchmark_resolve_aliases I18N_CONFORMANCE_POSTGRES_DSN I18N_POSTGRES_DSN I18N_POSTGRES_URL POSTGRES_DSN || return $?
  benchmark_resolve_aliases I18N_CONFORMANCE_REQUIRE_POSTGRES I18N_REQUIRE_POSTGRES || return $?

  if [[ -z "$summary_source" || -z "$summary_value" ]]; then
    echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
    return 1
  fi
  if [[ -n "$go_source" && -z "$go_value" ]]; then
    echo "error: resolved Go binary must not be empty" >&2
    return 1
  fi
  I18N_SUMMARY_FILE="$summary_value"
  I18N_CONFORMANCE_SUMMARY_FILE="$summary_value"
  I18N_CONFORMANCE_SUITE="$suite_value"
  I18N_SUITE_SELECTOR="$suite_value"
  benchmark_go_binary="${go_value:-go}"
  export I18N_SUMMARY_FILE I18N_CONFORMANCE_SUMMARY_FILE I18N_CONFORMANCE_SUITE I18N_SUITE_SELECTOR
}

benchmark_init() {
  expected_suite="$1"
  root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
  cd "$root_dir"
  umask 077
  benchmark_temp_files=()
  trap benchmark_on_exit EXIT
  if ! benchmark_validate_environment; then
    benchmark_emergency_failure invalid_invocation invalid_environment "benchmark environment validation failed; no native command was executed" 2
    return 2
  fi

  local summary_parent summary_base evidence_input artifact_input
  I18N_SUMMARY_FILE="$(benchmark_absolute_path "$I18N_SUMMARY_FILE")"
  I18N_CONFORMANCE_SUMMARY_FILE="$I18N_SUMMARY_FILE"
  summary_parent="$(dirname "$I18N_SUMMARY_FILE")"
  summary_base="$(basename "$I18N_SUMMARY_FILE")"
  if [[ -L "$summary_parent" ]]; then
    benchmark_emergency_failure invalid_invocation unsafe_summary_path "summary parent must not be a symlink" 2
    return 2
  fi
  mkdir -p "$summary_parent"
  summary_parent="$(cd -P "$summary_parent" && pwd)"
  I18N_SUMMARY_FILE="$summary_parent/$summary_base"
  I18N_CONFORMANCE_SUMMARY_FILE="$I18N_SUMMARY_FILE"

  evidence_input="$(benchmark_absolute_path "${I18N_EVIDENCE_DIR:-$root_dir/.tmp/benchmark-evidence}")"
  if [[ -L "$evidence_input" || ( -e "$evidence_input" && ! -d "$evidence_input" ) ]]; then
    benchmark_emergency_failure invalid_invocation unsafe_evidence_path "evidence path must be a real directory" 2
    return 2
  fi
  mkdir -p "$evidence_input"
  chmod 700 "$evidence_input"
  evidence_parent="$(cd -P "$evidence_input" && pwd)"

  artifact_input=""
  if [[ -n "${I18N_ARTIFACT_DIR:-}" ]]; then
    artifact_input="$(benchmark_absolute_path "$I18N_ARTIFACT_DIR")"
    if [[ -L "$artifact_input" || ( -e "$artifact_input" && ! -d "$artifact_input" ) ]]; then
      benchmark_emergency_failure invalid_invocation unsafe_artifact_path "artifact path must be a real directory" 2
      return 2
    fi
    mkdir -p "$artifact_input"
    chmod 700 "$artifact_input"
    artifact_parent="$(cd -P "$artifact_input" && pwd)"
    case "$I18N_SUMMARY_FILE" in
      "$artifact_parent"/*)
        benchmark_emergency_failure invalid_invocation summary_artifact_collision "summary path must be outside I18N_ARTIFACT_DIR" 2
        return 2
        ;;
    esac
  else
    artifact_parent="$evidence_parent"
  fi

  benchmark_reset_summary || return $?
  evidence_dir="$(mktemp -d "$evidence_parent/$expected_suite.run.XXXXXXXX")"
  chmod 700 "$evidence_dir"
  benchmark_nonce="$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')"
  benchmark_run_id="${expected_suite}.${benchmark_nonce}.$$"
  if [[ -n "$artifact_input" ]]; then
    artifact_dir="$artifact_parent/$benchmark_run_id"
    if ! mkdir "$artifact_dir"; then
      benchmark_emit_common failed artifact_run_collision "could not reserve exclusive artifact run directory $artifact_dir" || true
      return 4
    fi
  else
    artifact_dir="$evidence_dir/artifacts"
    mkdir -p "$artifact_dir"
  fi
  chmod 700 "$artifact_dir"
  case "$I18N_SUMMARY_FILE" in
    "$evidence_dir"/*|"$artifact_dir"/*)
      benchmark_emit_common failed summary_artifact_collision "summary path collides with per-run evidence/artifact paths" || true
      return 2
      ;;
  esac
  path_resolution_base="$evidence_dir"
  native_report="$evidence_dir/native-report.json"
  native_stdout="$evidence_dir/native-stdout.json"
  native_stderr="$evidence_dir/native-stderr.log"
  native_execution_file="$evidence_dir/native-execution.json"
  native_summary_candidate="$evidence_dir/native-summary.json"
  adapter_summary_candidate="$evidence_dir/adapter-candidate.json"
  run_identity_file="$evidence_dir/run-identity.json"
  local path
  for path in "$native_report" "$native_stdout" "$native_stderr" "$native_execution_file" "$native_summary_candidate" "$adapter_summary_candidate"; do
    benchmark_reserve_file "$path" || return $?
  done
  benchmark_write_run_identity
  benchmark_tmp_parent="$(benchmark_portable_temp_parent)"
  mkdir -p "$benchmark_tmp_parent"
  benchmark_checksum_tmp=""

  export I18N_BENCHMARK_RUN_ID="$benchmark_run_id"
  export I18N_BENCHMARK_RUN_IDENTITY_FILE="$run_identity_file"
  export I18N_BENCHMARK_EVIDENCE_ROOT="$evidence_dir"
  export I18N_BENCHMARK_ARTIFACT_ROOT="$artifact_dir"
  export I18N_BENCHMARK_PATH_RESOLUTION_BASE="$path_resolution_base"
  echo "benchmark evidence root: $evidence_dir" >&2
  echo "benchmark artifact root: $artifact_dir" >&2
  echo "benchmark path resolution base: $path_resolution_base" >&2
  echo "benchmark run identity: $benchmark_run_id ($run_identity_file)" >&2

  if [[ -n "${I18N_SUITE_KIND:-}" && "$I18N_SUITE_KIND" != benchmark ]]; then
    benchmark_emit_common invalid_invocation wrong_kind "expected I18N_SUITE_KIND=benchmark, got $I18N_SUITE_KIND" || true
    return 2
  fi
  if [[ -n "${I18N_SUITE_SELECTOR:-}" && "$I18N_SUITE_SELECTOR" != "$expected_suite" ]]; then
    benchmark_emit_common invalid_invocation wrong_suite "expected I18N_SUITE_SELECTOR=$expected_suite, got $I18N_SUITE_SELECTOR" || true
    return 2
  fi
}

benchmark_mirror_native_stdout() {
  [[ -s "$native_stdout" ]] || return 0
  echo "native stdout diagnostics (full output retained at $native_stdout):" >&2
  if ! node - "$native_stdout" <<'NODE' >&2
const fs = require('fs');
const value = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const result = value && typeof value.result === 'object' && value.result !== null ? value.result : {};
const secrets = [...new Set([process.env.I18N_CONFORMANCE_POSTGRES_DSN, process.env.I18N_POSTGRES_DSN, process.env.I18N_POSTGRES_URL, process.env.POSTGRES_DSN].filter(Boolean))];
function redact(text) {
  let output = String(text);
  for (const secret of secrets) {
    output = output.split(secret).join('[REDACTED_POSTGRES_DSN]');
    const trimmed = secret.trim();
    if (trimmed && trimmed !== secret) output = output.split(trimmed).join('[REDACTED_POSTGRES_DSN]');
  }
  return output.replace(/[Pp][Oo][Ss][Tt][Gg][Rr][Ee][Ss](?:[Qq][Ll])?:\/\/[^\s"']+/g, '[REDACTED_POSTGRES_DSN]');
}
const diagnostics = {
  status: value.status ?? result.status ?? null,
  error: value.error ?? result.error ?? null,
  error_code: value.error_code ?? result.error_code ?? null,
  warnings: value.warnings ?? result.warnings ?? [],
  limitations: value.limitations ?? result.limitations ?? [],
};
console.log(redact(JSON.stringify(diagnostics)));
NODE
  then
    echo "native stdout was not JSON; retained at $native_stdout" >&2
  fi
}

benchmark_execute_native() {
  echo "running: $native_command" >&2
  started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  set +e
  I18N_BENCHMARK_RUN_ID="$benchmark_run_id" \
  I18N_BENCHMARK_RUN_IDENTITY_FILE="$run_identity_file" \
  I18N_BENCHMARK_EVIDENCE_ROOT="$evidence_dir" \
  I18N_BENCHMARK_ARTIFACT_ROOT="$artifact_dir" \
  I18N_BENCHMARK_PATH_RESOLUTION_BASE="$path_resolution_base" \
    "$@" > "$native_stdout" 2> "$native_stderr"
  native_exit=$?
  set -e
  finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  BENCHMARK_EXECUTION_FILE="$native_execution_file" \
  BENCHMARK_RUN_ID="$benchmark_run_id" BENCHMARK_SUITE="$expected_suite" \
  BENCHMARK_COMMAND="$native_command" BENCHMARK_COMMAND_FILE="$evidence_dir/native-command.txt" \
  BENCHMARK_EXIT_CODE="$native_exit" BENCHMARK_STARTED_AT="$started_at" BENCHMARK_FINISHED_AT="$finished_at" \
  BENCHMARK_NATIVE_REPORT="$native_report" BENCHMARK_NATIVE_STDOUT="$native_stdout" BENCHMARK_NATIVE_STDERR="$native_stderr" \
    node <<'NODE'
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
function hash(file) {
  try { return crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex'); }
  catch (error) { if (error.code === 'ENOENT') return null; throw error; }
}
const execution = {
  schemaVersion: 'i18n.benchmark-native-execution.v1', run_id: process.env.BENCHMARK_RUN_ID,
  kind: 'benchmark', suite: process.env.BENCHMARK_SUITE,
  command: process.env.BENCHMARK_COMMAND, command_file: process.env.BENCHMARK_COMMAND_FILE,
  exit_code: Number(process.env.BENCHMARK_EXIT_CODE), started_at: process.env.BENCHMARK_STARTED_AT,
  finished_at: process.env.BENCHMARK_FINISHED_AT, native_report: process.env.BENCHMARK_NATIVE_REPORT,
  native_report_sha256: hash(process.env.BENCHMARK_NATIVE_REPORT),
  stdout_file: process.env.BENCHMARK_NATIVE_STDOUT, stdout_sha256: hash(process.env.BENCHMARK_NATIVE_STDOUT),
  stderr_file: process.env.BENCHMARK_NATIVE_STDERR, stderr_sha256: hash(process.env.BENCHMARK_NATIVE_STDERR),
};
const file = process.env.BENCHMARK_EXECUTION_FILE;
const temporary = path.join(path.dirname(file), `.execution.${process.pid}.${Date.now()}`);
try {
  fs.writeFileSync(temporary, JSON.stringify(execution, null, 2) + '\n', {mode: 0o600, flag: 'wx'});
  fs.renameSync(temporary, file);
  fs.chmodSync(file, 0o600);
} finally {
  try { fs.unlinkSync(temporary); } catch (error) { if (error.code !== 'ENOENT') throw error; }
}
NODE
  local file
  for file in "$native_report" "$native_stdout" "$native_stderr" "$native_execution_file" "$evidence_dir/native-command.txt"; do
    if [[ -f "$file" && ! -L "$file" ]]; then
      benchmark_atomic_publish "$file" "$file" || return $?
    fi
  done
  benchmark_mirror_native_stdout
  if [[ -s "$native_stderr" ]]; then
    cat "$native_stderr" >&2
  fi
  echo "benchmark native exit=$native_exit suite=$expected_suite run_id=$benchmark_run_id" >&2
  echo "benchmark evidence root=$evidence_dir artifact root=$artifact_dir path resolution base=$path_resolution_base" >&2
  echo "benchmark summary path=$I18N_SUMMARY_FILE native execution=$native_execution_file" >&2
}

benchmark_run_native() {
  printf -v native_command '%q ' "$benchmark_go_binary" run ./cmd/benchmark "$expected_suite" "$@"
  native_command="${native_command% }"
  benchmark_write_text_atomic "$evidence_dir/native-command.txt" "$native_command"
  benchmark_execute_native "$benchmark_go_binary" run ./cmd/benchmark "$expected_suite" -output="$native_report" "$@"
}

benchmark_require_native_execution() {
  BENCHMARK_EXECUTION_FILE="$native_execution_file" BENCHMARK_IDENTITY_FILE="$run_identity_file" \
    node <<'NODE'
const fs = require('fs');
const execution = JSON.parse(fs.readFileSync(process.env.BENCHMARK_EXECUTION_FILE, 'utf8'));
const identity = JSON.parse(fs.readFileSync(process.env.BENCHMARK_IDENTITY_FILE, 'utf8'));
if (execution.run_id !== identity.run_id || execution.kind !== identity.kind || execution.suite !== identity.suite || !Number.isInteger(execution.exit_code)) throw new Error('native execution identity mismatch');
for (const file of [execution.command_file, execution.stdout_file, execution.stderr_file]) if (!fs.statSync(file).isFile()) throw new Error(`invalid native execution file ${file}`);
NODE
}

benchmark_adapt() {
  if ! benchmark_require_native_execution; then
    benchmark_emit_common failed native_execution_missing "native execution evidence is missing or does not match run $benchmark_run_id" || true
    return 1
  fi
  if [[ "$native_exit" -eq 0 && ! -s "$native_report" && ! -s "$native_stdout" ]]; then
    benchmark_emit_common failed native_output_missing "native command exited 0 without fresh output for run $benchmark_run_id; no preexisting summary was reused" || true
    return 1
  fi
  local adapter_native_report="$native_report"
  if [[ ! -s "$adapter_native_report" && -s "$native_stdout" ]]; then
    adapter_native_report="$native_stdout"
  fi
  benchmark_reserve_file "$adapter_summary_candidate" || return $?
  set +e
  "$benchmark_go_binary" run ./cmd/benchmarkreport \
    -expected-kind benchmark -expected-suite "$expected_suite" \
    -native-report "$adapter_native_report" -summary "$adapter_summary_candidate" \
    -native-exit-code "$native_exit" -command "$native_command" \
    -started-at "$started_at" -finished-at "$finished_at" \
    -evidence-file "$native_stdout" -evidence-file "$native_stderr" \
    -evidence-file "$evidence_dir/native-command.txt" \
    -evidence-file "$run_identity_file" -evidence-file "$native_execution_file" "$@" \
    > "$evidence_dir/adapter-summary.json" 2> "$evidence_dir/adapter-stderr.log"
  local wrapper_exit=$?
  set -e
  cat "$evidence_dir/adapter-stderr.log" >&2
  if [[ ! -s "$adapter_summary_candidate" ]]; then
    benchmark_emit_common failed summary_missing "benchmark adapter exited $wrapper_exit without a fresh candidate summary for run $benchmark_run_id" || true
    return 1
  fi
  if ! benchmark_bind_fresh_summary "$adapter_summary_candidate" adapter; then
    benchmark_atomic_publish "$adapter_summary_candidate" "$evidence_dir/invalid-common-summary.json" || true
    benchmark_emit_common failed invalid_summary "benchmark adapter produced an invalid, stale, or wrong-identity summary for run $benchmark_run_id" || true
    return 1
  fi
  benchmark_publish_candidate "$adapter_summary_candidate" || {
    benchmark_emit_common failed summary_publication_failed "could not atomically publish the adapted summary for run $benchmark_run_id" || true
    return 1
  }
  return "$wrapper_exit"
}

benchmark_validate_working() {
  local exit_code="$1"
  local output="$2"
  benchmark_make_temp "$evidence_dir" "validation"
  local temporary="$benchmark_last_temp"
  set +e
  "$benchmark_go_binary" run ./scripts/build/summarycmd validate \
    --expected-kind benchmark --expected-suite "$expected_suite" \
    --file "$I18N_SUMMARY_FILE" --exit-code "$exit_code" \
    > "$temporary" 2> "$evidence_dir/summary-validation-stderr.log"
  local status=$?
  set -e
  if [[ -s "$temporary" ]]; then
    benchmark_atomic_publish "$temporary" "$output" || return $?
  fi
  return "$status"
}

benchmark_write_checksums() {
  local root="$1"
  [[ -d "$root" ]] || return 0
  benchmark_make_temp "$benchmark_tmp_parent" "benchmark-checksums"
  benchmark_checksum_tmp="$benchmark_last_temp"
  (
    cd "$root"
    find . -type f ! -name SHA256SUMS ! -name 'benchmark-checksums.*' -exec sha256sum {} +
  ) > "$benchmark_checksum_tmp"
  benchmark_atomic_publish "$benchmark_checksum_tmp" "$root/SHA256SUMS"
  rm -f -- "$benchmark_checksum_tmp"
  benchmark_checksum_tmp=""
}

benchmark_finalize_evidence() {
  find "$evidence_dir" -type d -exec chmod 700 {} +
  find "$evidence_dir" -type f -exec chmod 600 {} +
  if [[ -d "$artifact_dir" ]]; then
    find "$artifact_dir" -type d -exec chmod 700 {} +
    find "$artifact_dir" -type f -exec chmod 600 {} +
  fi
  BENCHMARK_MANIFEST="$evidence_dir/evidence-manifest.json" \
  BENCHMARK_RUN_ID="$benchmark_run_id" BENCHMARK_EVIDENCE_ROOT="$evidence_dir" BENCHMARK_ARTIFACT_ROOT="$artifact_dir" \
    node <<'NODE'
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const roots = [{name: 'evidence', root: process.env.BENCHMARK_EVIDENCE_ROOT}, {name: 'artifact', root: process.env.BENCHMARK_ARTIFACT_ROOT}];
const files = [];
function walk(rootName, root, directory) {
  for (const entry of fs.readdirSync(directory, {withFileTypes: true})) {
    const absolute = path.join(directory, entry.name);
    if (entry.isSymbolicLink()) throw new Error(`symlink in final evidence: ${absolute}`);
    if (entry.isDirectory()) { walk(rootName, root, absolute); continue; }
    if (!entry.isFile()) throw new Error(`non-regular file in final evidence: ${absolute}`);
    if (entry.name === 'SHA256SUMS' || absolute === process.env.BENCHMARK_MANIFEST || entry.name.startsWith('benchmark-checksums.')) continue;
    const data = fs.readFileSync(absolute);
    files.push({root: rootName, path: absolute, relative_path: path.relative(root, absolute), bytes: data.length, sha256: crypto.createHash('sha256').update(data).digest('hex')});
  }
}
for (const item of roots) if (fs.existsSync(item.root)) walk(item.name, item.root, item.root);
files.sort((a, b) => (a.root + '\0' + a.path).localeCompare(b.root + '\0' + b.path));
const manifest = {schemaVersion: 'i18n.benchmark-evidence-manifest.v1', run_id: process.env.BENCHMARK_RUN_ID, created_at: new Date().toISOString(), path_resolution_base: process.env.BENCHMARK_PATH_BASE || process.env.BENCHMARK_EVIDENCE_ROOT, files};
const file = process.env.BENCHMARK_MANIFEST;
const temporary = path.join(path.dirname(file), `.manifest.${process.pid}.${Date.now()}`);
try {
  fs.writeFileSync(temporary, JSON.stringify(manifest, null, 2) + '\n', {mode: 0o600, flag: 'wx'});
  fs.renameSync(temporary, file);
  fs.chmodSync(file, 0o600);
} finally {
  try { fs.unlinkSync(temporary); } catch (error) { if (error.code !== 'ENOENT') throw error; }
}
NODE
  benchmark_write_checksums "$artifact_dir"
  if [[ "$artifact_dir" != "$evidence_dir" ]]; then
    benchmark_write_checksums "$evidence_dir"
  fi
}

benchmark_verify_final_artifacts() {
  BENCHMARK_MANIFEST="$evidence_dir/evidence-manifest.json" \
  BENCHMARK_RUN_ID="$benchmark_run_id" BENCHMARK_EVIDENCE_ROOT="$evidence_dir" BENCHMARK_ARTIFACT_ROOT="$artifact_dir" \
    node <<'NODE'
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const manifest = JSON.parse(fs.readFileSync(process.env.BENCHMARK_MANIFEST, 'utf8'));
if (manifest.run_id !== process.env.BENCHMARK_RUN_ID) throw new Error('artifact manifest run identity mismatch');
const expected = new Map(manifest.files.map(file => [`${file.root}\0${file.path}`, file]));
const actual = new Map();
const roots = [{name: 'evidence', root: process.env.BENCHMARK_EVIDENCE_ROOT}, {name: 'artifact', root: process.env.BENCHMARK_ARTIFACT_ROOT}];
function walk(rootName, root, directory) {
  for (const entry of fs.readdirSync(directory, {withFileTypes: true})) {
    const absolute = path.join(directory, entry.name);
    if (entry.isSymbolicLink()) throw new Error(`symlink in final evidence: ${absolute}`);
    if (entry.isDirectory()) { walk(rootName, root, absolute); continue; }
    if (!entry.isFile()) throw new Error(`non-regular file in final evidence: ${absolute}`);
    if (entry.name === 'SHA256SUMS' || absolute === process.env.BENCHMARK_MANIFEST || entry.name.startsWith('benchmark-checksums.')) continue;
    const data = fs.readFileSync(absolute);
    actual.set(`${rootName}\0${absolute}`, {bytes: data.length, sha256: crypto.createHash('sha256').update(data).digest('hex')});
  }
}
for (const item of roots) if (fs.existsSync(item.root)) walk(item.name, item.root, item.root);
for (const [key, file] of expected) {
  const current = actual.get(key);
  if (!current || current.bytes !== file.bytes || current.sha256 !== file.sha256) throw new Error(`artifact set/hash changed: ${file.path}`);
}
for (const key of actual.keys()) if (!expected.has(key)) throw new Error(`undeclared final artifact: ${key.split('\0')[1]}`);
NODE
  (cd "$artifact_dir" && sha256sum -c SHA256SUMS >/dev/null)
  if [[ "$artifact_dir" != "$evidence_dir" ]]; then
    (cd "$evidence_dir" && sha256sum -c SHA256SUMS >/dev/null)
  fi
}

benchmark_print_status() {
  local exit_code="$1"
  if [[ -s "$I18N_SUMMARY_FILE" ]]; then
    node - "$I18N_SUMMARY_FILE" <<'NODE' >&2
const fs = require('fs');
try {
  const value = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
  const result = value.result && typeof value.result === 'object' ? value.result : {};
  console.log(JSON.stringify({status: value.status, error: value.error ?? null, outcome: result.outcome ?? null, acceptance_eligible: result.acceptance_eligible ?? null, performance_status: result.performance_status ?? null}));
} catch (error) { console.log(JSON.stringify({status: 'unreadable', error: error.message})); }
NODE
  fi
  echo "benchmark wrapper exit=$exit_code suite=$expected_suite run_id=${benchmark_run_id:-unknown}" >&2
  echo "benchmark final summary=$I18N_SUMMARY_FILE" >&2
  echo "benchmark final evidence root=${evidence_dir:-unknown} artifact root=${artifact_dir:-unknown} path resolution base=${path_resolution_base:-unknown}" >&2
}

benchmark_on_exit() {
  local status=$?
  trap - EXIT
  set +e
  if [[ -z "${evidence_dir:-}" || -z "${run_identity_file:-}" ]]; then
    benchmark_cleanup_temp_files
    exit "$status"
  fi
  local attempt validation_status finalization_status final_status code state
  for attempt in 1 2 3; do
    state="$(node - "$I18N_SUMMARY_FILE" "$run_identity_file" <<'NODE'
const fs = require('fs');
try {
  const value = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
  const identity = JSON.parse(fs.readFileSync(process.argv[3], 'utf8'));
  const bound = value.result && value.result.wrapper && value.result.wrapper.run_id === identity.run_id && value.result.wrapper.fresh_summary === true;
  console.log(`${value.status}/${bound ? 'bound' : 'unbound'}`);
} catch (error) { console.log('missing/unbound'); }
NODE
)"
    if [[ "$status" -eq 0 && "$state" != passed/bound ]]; then
      benchmark_emit_common failed invalid_zero_exit "wrapper reached exit 0 without a bound passed summary; result was $state" || true
      status=4
    elif [[ "$status" -ne 0 && ( "$state" == passed/bound || "$state" == missing/unbound || "$state" == */unbound ) ]]; then
      benchmark_emit_common failed nonzero_wrapper_exit "wrapper exited $status with summary state $state; any passed or stale result was superseded" || true
    fi

    benchmark_validate_working "$status" "$evidence_dir/validated-summary.json"
    validation_status=$?
    if [[ "$validation_status" -eq 0 ]] && benchmark_require_bound_summary; then
      benchmark_atomic_publish "$evidence_dir/validated-summary.json" "$I18N_SUMMARY_FILE"
      benchmark_atomic_publish "$evidence_dir/validated-summary.json" "$evidence_dir/common-summary.json"
      benchmark_finalize_evidence
      finalization_status=$?
      if [[ "$finalization_status" -eq 0 ]]; then
        benchmark_make_temp "$benchmark_tmp_parent" "final-validation"
        local final_output="$benchmark_last_temp"
        benchmark_validate_working "$status" "$final_output"
        final_status=$?
        if [[ "$final_status" -eq 0 ]] && benchmark_require_bound_summary && benchmark_verify_final_artifacts; then
          state="$(node -p "JSON.parse(require('fs').readFileSync('$I18N_SUMMARY_FILE','utf8')).status" 2>/dev/null)"
          if [[ "$status" -eq 0 && "$state" == passed ]] || [[ "$status" -ne 0 && "$state" != passed ]]; then
            benchmark_print_status "$status"
            benchmark_cleanup_temp_files
            exit "$status"
          fi
        fi
        code=final_validation_failed
      else
        code=evidence_finalization_failed
      fi
    else
      code=invalid_summary
    fi

    if [[ -s "$I18N_SUMMARY_FILE" ]]; then
      benchmark_atomic_publish "$I18N_SUMMARY_FILE" "$evidence_dir/invalid-common-summary.json" || true
    fi
    if [[ "$status" -eq 0 ]]; then status=1; fi
    benchmark_emit_common failed "$code" "benchmark wrapper $code on attempt $attempt for run $benchmark_run_id; original evidence is retained in $evidence_dir" || true
  done
  status=1
  benchmark_emit_common failed final_validation_failed "benchmark wrapper could not validate a truthful final result for run $benchmark_run_id; evidence is retained in $evidence_dir" || true
  benchmark_finalize_evidence || true
  benchmark_print_status "$status"
  benchmark_cleanup_temp_files
  exit "$status"
}
