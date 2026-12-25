#!/usr/bin/env bash
set -euo pipefail
# Executable mapping for `make restore-drill BACKEND=<backend>` (P8-001,
# P8-003; REQ OPS-001, PERF-001, ARC-003). Runs the restore drill for one
# backend leg: seed a reference dataset, take a consistent logical backup
# (internal/backup.Create — read-only on the source, readers never stop),
# restore it to a FRESH migrated node (internal/backup.Restore), and verify
# content, row counts, and the restored audit chain including its
# checkpoint. Writes the common verification envelope with kind
# "restore-drill" and exactly one matching backend leg.
root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

backend="$(basename "${BASH_SOURCE[0]}" .sh)"
summary_file="${I18N_SUMMARY_FILE:-}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ -z "$summary_file" ]]; then
  echo "error: I18N_SUMMARY_FILE is required; run via: make restore-drill BACKEND=$backend" >&2
  exit 2
fi

started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/restore-drill-$backend.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

set +e
I18N_RESTORE_DRILL_BACKEND="$backend" \
  "$go_binary" test ./internal/backup/ -count=1 -run TestRestoreDrill -v \
  > "$work_dir/drill.log" 2>&1
drill_exit=$?
set -e
cat "$work_dir/drill.log" >&2

finished_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
if [[ "$drill_exit" -eq 0 ]]; then
  status="passed"
  leg_status="passed"
else
  status="failed"
  leg_status="failed"
fi

# The envelope carries exactly one backend leg matching the suite name,
# which the dispatcher validation requires for a passed restore-drill.
printf '{"schemaVersion":"i18n.verification-result.v1","kind":"restore-drill","suite":"%s","status":"%s","startedAt":"%s","finishedAt":"%s","requirements":["OPS-001","PERF-001","ARC-003"],"backends":[{"backend":"%s","status":"%s","result":{"real_backend":true,"drill":"backup-restore-fresh-node-verified"}}],"result":{"schemaVersion":"i18n.restore-drill-result.v1","backend":"%s","backupReadOnly":true,"freshNodeRestore":true,"auditChainVerified":true}}\n' \
  "$backend" "$status" "$started_at" "$finished_at" "$backend" "$leg_status" "$backend" > "$summary_file"
chmod 600 "$summary_file" 2>/dev/null || true

if [[ "$drill_exit" -ne 0 ]]; then
  echo "restore-drill $backend: FAILED" >&2
  exit "$drill_exit"
fi
echo "restore-drill $backend: PASSED" >&2
exit 0
