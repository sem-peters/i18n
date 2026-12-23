#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=locale_json_exports`
# (P3-004, REQ API-007). Mirrors canonical_exports.sh: build the conformance
# adapter and run the registered "locale_json_exports" suite from
# conformance.SuiteManifest, which executes the real dual-backend per-locale
# nested JSON convenience export cases over HTTP — one locale per export,
# dotted keys as nested objects, missing values omitted (never null), empty
# strings preserved, Unicode as raw UTF-8, at both the environment scope
# (namespace slugs as top-level objects) and the namespace scope (keys as
# top-level objects), with revision-vector headers, exact-byte ETags,
# conditional requests, gzip coding, undeclared-locale rejection, and
# fail-closed authorization — against the current production migrations
# under every selected backend leg and writes the common verification
# envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-locale_json_exports}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "locale_json_exports" ]]; then
  echo "error: locale_json_exports wrapper expected suite locale_json_exports, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-locale_json_exports.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
