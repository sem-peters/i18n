#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=outbox_primitive`
# (P4-005, REQ RT-003). Mirrors mutation_audit.sh: build the conformance
# adapter and run the registered "outbox_primitive" suite from
# conformance.SuiteManifest, which executes the real dual-backend generic
# transactional outbox cases — event records inserted in the same database
# transaction as a fixture mutation, rolled-back fixtures leaving no event
# and no consumed sequence, committed fixtures leaving durable replay records
# readable after the writing transaction closed, injected before-commit and
# after-commit failures leaving neither uncommitted events nor committed
# changes without replay records, ordered per-stream replay with bounded
# pages, concurrent fixture appenders allocating unique monotonic sequences,
# and caller-defined stream/type/payload round-tripping verbatim as opaque
# data with no copy-planning or environment-replaced policy embedded in the
# primitive — against the current production migrations under every selected
# backend leg and writes the common verification envelope. It claims no hub
# wakeup, relay, compaction, or per-feature event emission (P5-003, OPS-005,
# P4-006/P5-001 own those).

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-outbox_primitive}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "outbox_primitive" ]]; then
  echo "error: outbox_primitive wrapper expected suite outbox_primitive, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-outbox_primitive.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
