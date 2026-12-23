#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=diff_receipts`
# (P4-003, REQ API-008, DFF-004, DOM-011). Mirrors outbox_primitive.sh: build
# the conformance adapter and run the registered "diff_receipts" suite from
# conformance.SuiteManifest, which executes the real dual-backend P4-003
# preview-receipt cases — the internal/receipts opaque receipt primitive
# (migration 0017) composed with the shared API-008 idempotency primitive
# (internal/idempotency) against the current production migrations, plus the
# service-level integration (internal/translations PreviewDiff /
# ValidatePreviewReceipt over the real P2 stack): token tampering and
# forgery rejection with only sha256(token) stored, source/target edits after
# issuance, a REAL environment-only reorder (structure-revision change,
# content revisions and change-set hash unchanged) invalidating the receipt,
# exact cross-flow operation binding, replay attacks on consumed receipts,
# stale-versus-completed-replay ordering (completed-record lookup before
# stale receipt/revision checks), concurrent same-key retries
# single-flighting, controllable-clock retention/expiry (fixed 900-second
# validity vs 400-day record retention, 410 without re-execution), and the
# fail-closed authorization boundary of preview issuance — under every
# selected backend leg and writes the common verification envelope. Eight
# registered preview_http_* cases additionally drive the full authenticated
# HTTP stack (wire-hash reproduction, strict-decode rejections, error
# mappings, replay envelopes, review-session receipt enforcement, namespace
# filtering and order=desc, cursor route-family binding, exact-string limit
# spelling, and the R-O admission controls). The suite claims no
# copy/exact-replace apply execution (P4-006/P4-007 own those).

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
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-diff_receipts.XXXXXX")"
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
