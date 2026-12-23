#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=optimistic_writes`
# (P2-008, REQ RT-001, DOM-011, API-008). Mirrors
# translation_crud_filters.sh: build the conformance adapter and run the
# registered "optimistic_writes" suite from conformance.SuiteManifest, which
# executes the real dual-backend optimistic single-value write cases —
# base-version compare-and-swap lifecycle, same-value races with a recorded
# 409 value_version_conflict while independent keys/locales commit
# independently, own-commit replay ordering (completed-record lookup before
# the stale base-version check), concurrent idempotent single-flight retry,
# payload-mismatch 409, expiry 410 without re-execution, and the P2-007
# round-1 F2 write-free conflict invariant (a recorded conflict commits the
# idempotency record but leaves no domain trace) — against the current
# production migrations under every selected backend leg and writes the
# common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-optimistic_writes}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "optimistic_writes" ]]; then
  echo "error: optimistic_writes wrapper expected suite optimistic_writes, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-optimistic_writes.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
