#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=mutation_audit`
# (P2-012, REQ OPS-004). Mirrors optimistic_writes.sh: build the conformance
# adapter and run the registered "mutation_audit" suite from
# conformance.SuiteManifest, which executes the real dual-backend
# operation-level mutation auditing cases — translation writes recording
# actor, scope, revision, and change counts through the P1-005 durable
# AuditAppender via the audit package's TranslationBridge (at the service
# layer and through the canonical HTTP API layer), required-field and
# closed-set rejections failing closed, rollback and known-failure outcomes
# emitting no audit event, replays never re-emitting, audit-sink failures
# never failing the committed mutation, and no old/new value history
# retained — against the current production migrations under every selected
# backend leg and writes the common verification envelope. It claims no
# P7-003 tamper-evidence completion.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-mutation_audit}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "mutation_audit" ]]; then
  echo "error: mutation_audit wrapper expected suite mutation_audit, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-mutation_audit.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
