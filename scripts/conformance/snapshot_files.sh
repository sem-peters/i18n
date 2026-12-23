#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=snapshot_files`
# (P3-002, REQ API-003, SEC-004). Mirrors snapshot_reads.sh: build the
# conformance adapter and run the registered "snapshot_files" suite from
# conformance.SuiteManifest, which executes the real dual-backend disk-backed
# snapshot management cases over HTTP — access-controlled bounded temporary
# files, temporary-storage limit enforcement, cleanup on success/error/client
# disconnect, transaction-release-before-streaming, and streamed byte
# coherence — against the current production migrations under every selected
# backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-snapshot_files}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "snapshot_files" ]]; then
  echo "error: snapshot_files wrapper expected suite snapshot_files, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-snapshot_files.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
