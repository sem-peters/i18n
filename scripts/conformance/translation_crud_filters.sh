#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=translation_crud_filters`
# (P2-007, REQ DOM-007, DOM-010, DOM-012, API-008). Mirrors
# translation_semantics.sh: build the conformance adapter and run the
# registered "translation_crud_filters" suite from conformance.SuiteManifest,
# which executes the real dual-backend translation application-service cases —
# environment-local create/read/update/delete, exact/prefix key filters,
# locale/namespace/missing/empty state filters, deterministic cursor pagination
# (including under concurrent insertion), the integrated translation-aware
# environment-local DELETE acceptance (key presence, exact/missing values,
# revisions, authorization, audit evidence), and API-008 on every public
# mutation (replay, concurrent single-flight, payload-mismatch 409, expiry 410
# without re-execution) — against the current production migrations under every
# selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-translation_crud_filters}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "translation_crud_filters" ]]; then
  echo "error: translation_crud_filters wrapper expected suite translation_crud_filters, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-translation_crud_filters.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
