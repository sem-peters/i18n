#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=copy_planning`
# (P4-004, REQ DFF-003, DOM-006). Mirrors diff_taxonomy.sh: build the
# conformance adapter and run the registered "copy_planning" suite from
# conformance.SuiteManifest, which executes the real dual-backend
# previous-environment mirror planning cases of internal/translations
# Service.PlanPreviousCopy at the service level — immediate-predecessor
# enforcement in the current linear order (including inserts and reorders),
# full-mirror plan equality proven by in-test apply with byte-exact equality
# against the source (independent snapshot reads plus a zero-delta fresh diff,
# including deletions and missing values), a self-contained plan artifact
# proven on a scratch target, missing-value and deletion propagation,
# empty-source edge cases, receipt binding inputs matching what
# internal/receipts validates, fail-closed both-sides authorization, and the
# deterministic change-set hash pinned to the P4-001 golden constant — against
# the current production migrations under every selected backend leg and
# writes the common verification envelope. It claims no apply, no outbox
# integration, no idempotency wrapping, and no HTTP routes (P4-006 owns
# those).

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-copy_planning}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "copy_planning" ]]; then
  echo "error: copy_planning wrapper expected suite copy_planning, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-copy_planning.XXXXXX")"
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
