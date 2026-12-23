#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=diff_receipts`
# (P4-003, REQ API-008, DFF-004, DOM-011). Mirrors the other security
# wrappers (exact_replace_contract.sh): build the security suite adapter and
# run the registered "diff_receipts" suite from conformance.SuiteManifest —
# the same cases the conformance adapter runs, emitted with kind "security" —
# which prove the P4-003 receipt security boundaries on both required
# backends against the current production migrations: receipt forgery and
# tampering attempts rejected (400 invalid_receipt) with only sha256(token)
# stored, exact cross-flow operation binding (a receipt never authorizes a
# different flow — 409 receipt_stale), replay attacks on consumed receipts
# under fresh keys and subjects, scope-bound capabilities (foreign application
# and changed namespace/locale scope presentations are 409 receipt_stale at
# suite level; the target/source environment binding halves are proven at unit
# level in internal/receipts), the fail-closed authorization boundary of
# preview issuance (no grants → denied, no receipt row written),
# stale-versus-completed-replay ordering, concurrent retry single-flight, and
# controllable-clock retention/expiry (fixed 900-second validity never
# extended by 400-day record retention; 410 without re-execution at idempotency
# expiry) — and writes the common verification envelope with kind "security".

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-diff_receipts}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "diff_receipts" ]]; then
  echo "error: diff_receipts wrapper expected suite diff_receipts, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/security-diff_receipts.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
# Run the suite's inner `go test` with the race detector and a bounded
# timeout. The securitysuite adapter also carries the flags directly on its
# own command line; the GOFLAGS export covers the general mechanism and any
# adapter that only honors the environment: a data race fails the leg and a
# hung suite fails within the bound instead of blocking the verification
# forever.
GOFLAGS="-race -timeout=20m ${GOFLAGS:-}" "$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
