#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=canonical_exports`
# (P3-003, REQ API-002, API-007). Mirrors snapshot_reads.sh: build the
# conformance adapter and run the registered "canonical_exports" suite from
# conformance.SuiteManifest, which executes the real dual-backend canonical
# bulk export format cases over HTTP — complete environment and namespace
# canonical exports preserving keys (including dotted keys), locales, per-value
# revisions, missing values (null), and empty strings ("") in one atomic
# snapshot, in both the canonical JSON and canonical NDJSON representations,
# with gzip coding preserving the exact uncompressed bytes, and golden files
# pinning the exact export bytes — against the current production migrations
# under every selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-canonical_exports}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "canonical_exports" ]]; then
  echo "error: canonical_exports wrapper expected suite canonical_exports, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-canonical_exports.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
