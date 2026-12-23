#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=atomic_copy`
# (P4-006, REQ DFF-003, DFF-004, DFF-005, DFF-006, RT-003, API-008, AUTH-003).
# Mirrors scripts/conformance/diff_receipts.sh: build the conformance adapter
# and run the registered "atomic_copy" suite from conformance.SuiteManifest,
# which executes the real dual-backend P4-006 atomic previous-environment copy
# cases — the copy-preview issuance through PlanPreviousCopy and the
# one-transaction copy apply (in-transaction authorization revalidation,
# predecessor re-resolution, receipt consumption, staged set-based mirror
# writes, exactly one environment-replaced outbox event) over the real P2
# stack with the receipts/idempotency/outbox wiring the production composition
# root builds — against the current production migrations on every selected
# backend leg and writes the common verification envelope. Cases: predecessor
# enforcement at apply, full-mirror equality after apply (REAL writes +
# independent verification reads), stale/tampered/unauthorized applies write
# nothing (zero row deltas), receipt attacks (forged/expired/wrong-operation/
# wrong-scope), authorization revocation between preview and apply,
# barrier-synchronized concurrent-edit invalidation, same-key replay /
# payload-mismatch 409 / expiry 410 with execution counters, the addendum §3
# no-op event, and mid-apply failure injection (rollback, no partial mirror,
# no orphan event).

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-atomic_copy}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "atomic_copy" ]]; then
  echo "error: atomic_copy wrapper expected suite atomic_copy, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-atomic_copy.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
# Run the suite's inner `go test` with the race detector and a bounded
# timeout. The inner test invocation lives inside the conformance adapter
# binary (cmd/conformance owns its command line), so the wrapper exports the
# flags through GOFLAGS, which the adapter's leg environment passes through to
# its `go test` subprocess: a data race fails the leg and a hung suite fails
# within the bound instead of blocking the verification forever.
GOFLAGS="-race -timeout=20m ${GOFLAGS:-}" "$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
