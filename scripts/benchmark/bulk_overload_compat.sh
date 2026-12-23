#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make benchmark SUITE=bulk_overload_compat`
# (P3-008, REQ SEC-004, PERF-002). Runs the real dual-backend
# overload-compatibility benchmark through cmd/benchmark, which drives the
# production translations service on isolated SQLite and PostgreSQL targets
# and proves the default overload controls permit sustained load (PERF-002
# compatibility) while lowered limits shed load correctly (SEC-004
# enforcement). The command writes the common verification envelope directly;
# run-suite.sh validates it with summarycmd.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

suite="${I18N_SUITE_SELECTOR:-bulk_overload_compat}"
summary_file="${I18N_SUMMARY_FILE:-}"
go_binary="${I18N_GO:-go}"

if [[ "$suite" != "bulk_overload_compat" ]]; then
  echo "error: bulk_overload_compat wrapper expected suite bulk_overload_compat, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/benchmark-bulk_overload_compat.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

evidence_dir="${I18N_EVIDENCE_DIR:-$work_dir/evidence}"
mkdir -p "$evidence_dir"
chmod 700 "$evidence_dir"

set +e
"$go_binary" run ./cmd/benchmark bulk_overload_compat \
  -summary="$summary_file" \
  -evidence-dir="$evidence_dir" \
  > "$evidence_dir/stdout.log" 2> "$evidence_dir/stderr.log"
status=$?
set -e
cat "$evidence_dir/stdout.log" >&2
cat "$evidence_dir/stderr.log" >&2
chmod 600 "$evidence_dir/stdout.log" "$evidence_dir/stderr.log" 2>/dev/null || true

if [[ ! -s "$summary_file" ]]; then
  echo "error: bulk_overload_compat exited $status without writing $summary_file" >&2
  if [[ "$status" -eq 0 ]]; then
    status=4
  fi
fi
exit "$status"
