#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=snapshot_reads`
# (P3-001, REQ API-002, DOM-011, DFF-004). Mirrors
# canonical_translation_api.sh: build the conformance adapter and run the
# registered "snapshot_reads" suite from conformance.SuiteManifest, which
# executes the real dual-backend revisioned snapshot export cases over HTTP —
# atomic revision vectors, export-scoped exportStructureHash recomputation from
# each declared export scope, strong exact-byte ETag algorithm v1 over actual
# response bytes, gzip weak ETags with weak-comparison conditional requests,
# old-validator 200/new coherent body vs current-validator 304, concurrent
# writers, export-affecting structure-only changes, the environment-only
# reorder same-hash/different-body rule (ADR-0019 section 5), fail-closed
# export authorization, and golden actual-byte revision-vector/ETag fixtures —
# against the current production migrations under every selected backend leg
# and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-snapshot_reads}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "snapshot_reads" ]]; then
  echo "error: snapshot_reads wrapper expected suite snapshot_reads, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-snapshot_reads.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
