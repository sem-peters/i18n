#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=write_idempotency`
# (P2-001, REQ API-008). Mirrors the other conformance wrappers: build the
# conformance adapter and run the registered "write_idempotency" suite from
# conformance.SuiteManifest, which executes the shared durable API-008
# primitive cases (concurrent single-flight replay, payload-mismatch 409,
# own-commit retry with completed-record lookup before stale checks, secret
# redaction, scope isolation, clock skew, recovery_required without
# re-execution, recorded failure replay, retention policy validation, and
# expiry 410 without re-execution including after cleanup) under every
# selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-write_idempotency}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "write_idempotency" ]]; then
  echo "error: write_idempotency wrapper expected suite write_idempotency, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-write-idempotency.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
