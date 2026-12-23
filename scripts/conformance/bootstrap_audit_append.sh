#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=bootstrap_audit_append`
# (P1-005, REQ SEC-002, OPS-004). Mirrors migrations.sh: build the
# conformance adapter and run the registered "bootstrap_audit_append" suite
# from conformance.SuiteManifest, which executes the early durable
# AuditAppender and its identity audit integration cases (durable hash-chained
# append, atomic rollback of the minimal bootstrap/recovery append,
# required-field validation, instance-administrator-marker persistence,
# identity-action integration, and chain verification) under every selected
# backend leg and writes the common verification envelope. Full P7-003
# tamper-evidence acceptance (checkpoints, compaction, key rotation) is
# separately owned and not claimed here.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bootstrap_audit_append}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "bootstrap_audit_append" ]]; then
  echo "error: bootstrap_audit_append wrapper expected suite bootstrap_audit_append, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-bootstrap-audit-append.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
