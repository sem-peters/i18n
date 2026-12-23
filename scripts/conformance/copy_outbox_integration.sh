#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=copy_outbox_integration`
# (P4-006, REQ RT-003, DFF-005, DFF-006, DOM-011, API-002). Mirrors
# scripts/conformance/diff_receipts.sh: build the conformance adapter and run
# the registered "copy_outbox_integration" suite from
# conformance.SuiteManifest, which executes the real dual-backend P4-006
# copy-apply/outbox integration cases — exactly one durable
# environment-replaced event per apply committed in the same transaction
# (rolled-back apply leaves no event and consumes no sequence; committed
# apply leaves a durable record read back through the outbox reader), event
# ordering and per-stream sequence advance, the addendum §3 no-op event shape
# (noop:true, zero change counts, unchanged revisions, advanced sequence),
# post-commit durability across a fresh service instance (simulated restart),
# and the explicit authorized REST snapshot refresh after apply (revision
# vector/ETag advance coherently) — against the current production migrations
# on every selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-copy_outbox_integration}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "copy_outbox_integration" ]]; then
  echo "error: copy_outbox_integration wrapper expected suite copy_outbox_integration, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-copy_outbox_integration.XXXXXX")"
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
