#!/usr/bin/env bash
set -euo pipefail

kind="${1:-}"
selector="${2:-}"
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

# These are initialized before any failure path so the EXIT trap can retain a
# manifest without ever removing the raw suite summary.
evidence_dir=""
manifest_file=""
summary_file=""
suite_exit=-1
validation_state=not_run

usage() {
  echo "usage: run-suite.sh {conformance|e2e|benchmark|security} SUITE | restore-drill BACKEND | phase-gate PHASE | traceability-check" >&2
}

json_quote() {
  local value="$1"
  value=${value//\\/\\\\}
  value=${value//\"/\\\"}
  value=${value//$'\b'/\\b}
  value=${value//$'\f'/\\f}
  value=${value//$'\n'/\\n}
  value=${value//$'\r'/\\r}
  value=${value//$'\t'/\\t}
  printf '"%s"' "$value"
}

write_manifest() {
  local exit_code="$1"
  [[ -n "$manifest_file" ]] || return 0
  set +e
  {
    printf '{\n'
    printf '  "schemaVersion": "i18n.verification-evidence.v1",\n'
    printf '  "kind": '; json_quote "$kind"; printf ',\n'
    printf '  "suite": '; json_quote "$selector"; printf ',\n'
    printf '  "exitCode": %d,\n' "$exit_code"
    printf '  "validation": '; json_quote "$validation_state"; printf ',\n'
    printf '  "rawSummary": '; json_quote "$summary_file"; printf ',\n'
    printf '  "suiteStdout": '; json_quote "$evidence_dir/suite.stdout.log"; printf ',\n'
    printf '  "suiteStderr": '; json_quote "$evidence_dir/suite.stderr.log"; printf ',\n'
    printf '  "artifactsDirectory": '; json_quote "$evidence_dir/artifacts"; printf ',\n'
    if [[ -f "$evidence_dir/validated-summary.json" ]]; then
      printf '  "validatedSummary": '; json_quote "$evidence_dir/validated-summary.json"; printf ',\n'
    else
      printf '  "validatedSummary": null,\n'
    fi
    if [[ -f "$evidence_dir/dispatcher-summary.json" ]]; then
      printf '  "dispatcherSummary": '; json_quote "$evidence_dir/dispatcher-summary.json"; printf '\n'
    else
      printf '  "dispatcherSummary": null\n'
    fi
    printf '}\n'
  } > "$manifest_file"
  chmod 600 "$manifest_file"
  set -e
}

trap 'exit_code=$?; write_manifest "$exit_code"; trap - EXIT; exit "$exit_code"' EXIT

emit_failure() {
  local status="$1"
  local code="$2"
  local message="$3"
  local exit_code="$4"
  local normalized_kind
  local normalized_suite

  case "${kind:-}" in
    conformance|e2e|benchmark|security|restore-drill|phase-gate|traceability-check)
      normalized_kind="$kind"
      ;;
    *)
      normalized_kind=unknown
      ;;
  esac
  normalized_suite="${selector:-$normalized_kind}"
  if [[ -z "$normalized_suite" ]]; then
    normalized_suite=unknown
  fi

  # Unknown is deliberately not a valid evidence identity. Do not turn an
  # invalid invocation into a passed or otherwise validatable unknown result.
  if [[ "$normalized_kind" == unknown ]]; then
    echo "error: $message" >&2
    exit "$exit_code"
  fi

  if [[ -n "$evidence_dir" ]]; then
    local failure_file="$evidence_dir/dispatcher-summary.json"
    if go run ./scripts/build/summarycmd emit \
      --kind "$normalized_kind" \
      --suite "$normalized_suite" \
      --status "$status" \
      --error-code "$code" \
      --error-message "$message" > "$failure_file"; then
      chmod 600 "$failure_file"
      cat "$failure_file"
    else
      echo "error: could not emit dispatcher failure envelope" >&2
    fi
  else
    go run ./scripts/build/summarycmd emit \
      --kind "$normalized_kind" \
      --suite "$normalized_suite" \
      --status "$status" \
      --error-code "$code" \
      --error-message "$message"
  fi
  exit "$exit_code"
}

if [[ $# -gt 2 ]]; then
  usage
  emit_failure invalid_invocation invalid_invocation "too many arguments" 2
fi

case "$kind" in
  conformance|e2e|benchmark|security)
    if [[ $# -ne 2 || -z "$selector" ]]; then
      echo "error: make $kind requires SUITE=<name>" >&2
      emit_failure invalid_invocation invalid_invocation "make $kind requires SUITE=<name>" 2
    fi
    if [[ ! "$selector" =~ ^[A-Za-z0-9][A-Za-z0-9_-]*$ ]]; then
      echo "error: invalid suite name $selector" >&2
      emit_failure invalid_invocation invalid_invocation "invalid suite name $selector" 2
    fi
    relative_path="scripts/$kind/$selector.sh"
    description="$kind suite '$selector'"
    ;;
  restore-drill)
    if [[ $# -ne 2 || ( "$selector" != "sqlite" && "$selector" != "postgres" ) ]]; then
      echo "error: make restore-drill requires BACKEND=sqlite or BACKEND=postgres" >&2
      emit_failure invalid_invocation invalid_invocation "make restore-drill requires BACKEND=sqlite or BACKEND=postgres" 2
    fi
    relative_path="scripts/restore-drill/$selector.sh"
    description="restore drill '$selector'"
    ;;
  phase-gate)
    if [[ $# -ne 2 || ! "$selector" =~ ^[0-9]+$ ]]; then
      echo "error: make phase-gate requires PHASE=<n>" >&2
      emit_failure invalid_invocation invalid_invocation "make phase-gate requires PHASE=<n>" 2
    fi
    relative_path="scripts/phase-gate/$selector.sh"
    description="phase gate $selector"
    ;;
  traceability-check)
    if [[ $# -ne 1 ]]; then
      echo "error: traceability-check does not accept a selector" >&2
      emit_failure invalid_invocation invalid_invocation "traceability-check does not accept a selector" 2
    fi
    relative_path="scripts/traceability-check.sh"
    description="traceability check"
    selector=traceability-check
    ;;
  *)
    usage
    emit_failure invalid_invocation invalid_invocation "unknown verification kind ${kind:-}" 2
    ;;
esac

if [[ ! -f "$root_dir/$relative_path" ]]; then
  message="$description is not implemented; expected executable $relative_path"
  echo "error: $message" >&2
  emit_failure not_implemented suite_not_implemented "$message" 3
fi
if [[ ! -x "$root_dir/$relative_path" ]]; then
  message="$description exists but $relative_path is not executable"
  echo "error: $message" >&2
  emit_failure not_implemented suite_not_executable "$message" 3
fi

evidence_parent="${I18N_EVIDENCE_DIR:-$root_dir/.tmp/verification-evidence}"
if [[ "$evidence_parent" != /* ]]; then
  evidence_parent="$root_dir/$evidence_parent"
fi
mkdir -p "$evidence_parent"
chmod 700 "$evidence_parent"
evidence_dir="$(mktemp -d "$evidence_parent/${kind}.${selector}.XXXXXXXX")"
chmod 700 "$evidence_dir"
manifest_file="$evidence_dir/manifest.json"
summary_file="$evidence_dir/raw-summary.json"
: > "$summary_file"
chmod 600 "$summary_file"
mkdir -p "$evidence_dir/artifacts"
chmod 700 "$evidence_dir/artifacts"
printf 'evidence directory: %s\nevidence manifest: %s\n' "$evidence_dir" "$manifest_file" >&2

set +e
I18N_SUMMARY_FILE="$summary_file" \
I18N_SUITE_KIND="$kind" \
I18N_SUITE_SELECTOR="$selector" \
I18N_EVIDENCE_DIR="$evidence_dir" \
I18N_ARTIFACT_DIR="$evidence_dir/artifacts" \
  "$root_dir/$relative_path" > "$evidence_dir/suite.stdout.log" 2> "$evidence_dir/suite.stderr.log"
suite_exit=$?
set -e
cat "$evidence_dir/suite.stdout.log" >&2
cat "$evidence_dir/suite.stderr.log" >&2
chmod 600 "$evidence_dir/suite.stdout.log" "$evidence_dir/suite.stderr.log"

if [[ ! -s "$summary_file" ]]; then
  message="$description exited $suite_exit without writing I18N_SUMMARY_FILE"
  echo "error: $message" >&2
  if [[ $suite_exit -eq 0 ]]; then
    suite_exit=4
  fi
  validation_state=missing
  emit_failure failed summary_missing "$message" "$suite_exit"
fi

if ! validated="$(go run ./scripts/build/summarycmd validate \
  --file "$summary_file" --exit-code "$suite_exit" \
  --expected-kind "$kind" --expected-suite "$selector" \
  2> "$evidence_dir/validation.stderr.log")"; then
  cat "$evidence_dir/validation.stderr.log" >&2
  message="$description returned an invalid verification envelope (process exit $suite_exit)"
  echo "error: $message" >&2
  if [[ $suite_exit -eq 0 ]]; then
    suite_exit=4
  fi
  validation_state=invalid
  emit_failure failed invalid_summary "$message" "$suite_exit"
fi
chmod 600 "$evidence_dir/validation.stderr.log"
printf '%s\n' "$validated" > "$evidence_dir/validated-summary.json"
chmod 600 "$evidence_dir/validated-summary.json"
validation_state=valid
printf '%s\n' "$validated"
exit "$suite_exit"
