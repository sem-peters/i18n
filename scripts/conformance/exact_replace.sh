#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=exact_replace`
# (P4-007, REQ API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007,
# RT-003). Mirrors scripts/conformance/atomic_copy.sh: build the conformance
# adapter and run the registered "exact_replace" suite from
# conformance.SuiteManifest, which executes the real dual-backend P4-007
# canonical exact-replace cases — the preview issuance (the complete canonical
# desired-state payload diffed against the current target under one snapshot
# identity, DFF-007) and the R-A three-phase apply (in-transaction
# authorization revalidation of the AUTH-003 exact-replace row,
# bound-revision revalidation, receipt consumption with the desired-payload
# and change-set hashes, staged set-based mirror writes, exactly one
# environment-replaced outbox event) over the real P2 stack with the
# receipts/idempotency/outbox wiring the production composition root builds —
# against the current production migrations on every selected backend leg and
# writes the common verification envelope. Cases: the P3-006 golden
# apply/rollback/retry matrix made REAL (creations/modifications/deletions,
# missing/empty/all-null handling, omitted-key deletion, omitted-namespace/
# locale validation rollback, stale revision and hash mismatch rollbacks,
# completed-record replay before stale rejection, same-key/payload replay,
# different-payload 409, expired-key 410 without re-execution, the no-op event
# shape, mid-apply failure injection), post-apply target-equals-desired by
# independent reads, barrier-synchronized concurrent-edit invalidation,
# bounded-memory large-payload evidence, authorization/receipt/idempotency
# attacks with zero row deltas, and the HTTP wire contract over the
# authenticated stack.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-exact_replace}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "exact_replace" ]]; then
  echo "error: exact_replace wrapper expected suite exact_replace, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-exact_replace.XXXXXX")"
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
