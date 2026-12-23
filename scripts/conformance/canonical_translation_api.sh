#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=canonical_translation_api`
# (P2-009, REQ API-001, API-006, API-008, AUTH-003). Mirrors
# optimistic_writes.sh: build the conformance adapter and run the registered
# "canonical_translation_api" suite from conformance.SuiteManifest, which
# executes the real dual-backend canonical REST translation endpoint cases
# over HTTP — canonical request/response shapes, structured errors,
# action-specific authorization (content.read vs content.write), no value
# content exposed to write-only callers, and API-008 write idempotency
# (concurrent same-key single-flight, payload-mismatch 409, stale-revision
# replay ordering, expiry 410 without re-execution, recorded-conflict replay)
# plus OpenAPI contract tests — against the current production migrations
# under every selected backend leg and writes the common verification
# envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-canonical_translation_api}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "canonical_translation_api" ]]; then
  echo "error: canonical_translation_api wrapper expected suite canonical_translation_api, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-canonical_translation_api.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
