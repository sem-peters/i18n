#!/usr/bin/env bash
set -euo pipefail

# scripts/phase-gate/9.sh — Phase 9 exit gate (HONEST STUB).
#
# The Phase 9 suites (docs/implementation-plan.md, "Phase 9 exit
# gate") are not yet implemented. This stub deliberately FAILS with a clear
# phase_gate_not_implemented error instead of running another phase's
# suites and emitting false passage evidence. It is replaced by the real
# gate when the Phase 9 suites land.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

kind="${I18N_SUITE_KIND:-phase-gate}"
selector="${I18N_SUITE_SELECTOR:-9}"
summary_file="${I18N_SUMMARY_FILE:-}"

if [[ -z "$summary_file" ]]; then
  echo "error: I18N_SUMMARY_FILE is required; run via: make phase-gate PHASE=9" >&2
  exit 2
fi

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

message="phase gate 9 is not yet implemented: the Phase 9 suites have not landed; this stub fails honestly rather than emitting false passage evidence"

set +e
go run ./scripts/build/summarycmd emit \
  --kind phase-gate --suite 9 --status failed \
  --error-code phase_gate_not_implemented \
  --error-message "$message" > "$summary_file" 2>/dev/null
emit_exit=$?
set -e
if [[ "$emit_exit" -ne 0 || ! -s "$summary_file" ]]; then
  printf '{"schemaVersion":"i18n.verification-result.v1","kind":"phase-gate","suite":"9","status":"failed","startedAt":"%s","finishedAt":"%s","requirements":[],"backends":[],"error":{"code":"phase_gate_not_implemented","message":"%s"}}\n' \
    "$started_at" "$finished_at" "$message" > "$summary_file"
fi
chmod 600 "$summary_file" 2>/dev/null || true
printf 'phase-gate 9: FAILED [phase_gate_not_implemented] %s\n' "$message" >&2
exit 1
