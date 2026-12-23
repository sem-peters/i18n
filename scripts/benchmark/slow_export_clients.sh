#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make benchmark SUITE=slow_export_clients`
# (P3-002, REQ API-003, SEC-004). Runs the real dual-backend slow-client
# benchmark through cmd/benchmark, which drives the production translations
# service's disk-backed export path (Service.ExportSnapshotFile) on isolated
# SQLite and PostgreSQL targets and streams each materialized snapshot to a
# deliberately slow consumer while sampling pool, heap, and temporary-storage
# state. The command writes the common verification envelope directly;
# run-suite.sh validates it with summarycmd.
#
# Unlike the reference-acceptance benchmark suites (which use the
# native-report + benchmarkreport adapter two-phase integrity binding in
# common.sh), this functional slow-client verification writes its envelope
# directly; the envelope carries real_backend=true, synthetic=false, and the
# per-leg measurements, and is validated by summarycmd against the benchmark
# passed-evidence rules.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"
umask 077

suite="${I18N_SUITE_SELECTOR:-slow_export_clients}"
summary_file="${I18N_SUMMARY_FILE:-}"
go_binary="${I18N_GO:-go}"

if [[ "$suite" != "slow_export_clients" ]]; then
  echo "error: slow_export_clients wrapper expected suite slow_export_clients, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/benchmark-slow_export_clients.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

evidence_dir="${I18N_EVIDENCE_DIR:-$work_dir/evidence}"
mkdir -p "$evidence_dir"
chmod 700 "$evidence_dir"

set +e
"$go_binary" run ./cmd/benchmark slow_export_clients \
  -summary="$summary_file" \
  -evidence-dir="$evidence_dir" \
  > "$evidence_dir/stdout.log" 2> "$evidence_dir/stderr.log"
status=$?
set -e
cat "$evidence_dir/stdout.log" >&2
cat "$evidence_dir/stderr.log" >&2
chmod 600 "$evidence_dir/stdout.log" "$evidence_dir/stderr.log" 2>/dev/null || true

if [[ ! -s "$summary_file" ]]; then
  echo "error: slow_export_clients exited $status without writing $summary_file" >&2
  if [[ "$status" -eq 0 ]]; then
    status=4
  fi
fi
exit "$status"
