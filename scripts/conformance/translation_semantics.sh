#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=translation_semantics`
# (P2-006, REQ DOM-007, DOM-008, DOM-009, DOM-011, DOM-013). Mirrors
# namespaces.sh: build the conformance adapter and run the registered
# "translation_semantics" suite from conformance.SuiteManifest, which executes
# the real dual-backend translation storage cases — key grammar,
# environment-local presence, exact UTF-8 values, missing/empty distinction,
# value versions, scope revisions, size limits, and the translation-aware
# storage deletion/revision effects — against the current production
# migrations under every selected backend leg and writes the common
# verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-translation_semantics}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "translation_semantics" ]]; then
  echo "error: translation_semantics wrapper expected suite translation_semantics, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-translation_semantics.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
