#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=bulk_upsert`
# (P3-005, REQ API-004, API-006, API-008, DOM-013). Mirrors
# canonical_translation_api.sh: build the conformance adapter and run the
# registered "bulk_upsert" suite from conformance.SuiteManifest, which
# executes the real dual-backend atomic canonical bulk upsert endpoint cases
# over HTTP — JSON/NDJSON canonical batches under the DOM-013 10,000-value/
# 32-MiB limits, per-value base-revision compare-and-swap, all-or-nothing
# rollback, omission preservation, existing-namespace key creation, set-
# missing null cells, and API-008 write idempotency (concurrent same-key
# single-flight, payload-mismatch 409, stale-revision replay ordering,
# expiry 410 without re-execution, JSON-vs-NDJSON payload-hash distinction)
# — against the current production migrations under every selected backend
# leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-bulk_upsert}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "bulk_upsert" ]]; then
  echo "error: bulk_upsert wrapper expected suite bulk_upsert, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-bulk_upsert.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
