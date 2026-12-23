#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make conformance SUITE=structure_api`
# (P2-014, REQ API-001, API-008, AUTH-003, DOM-001, DOM-004, DOM-005, DOM-006).
# Mirrors mutation_audit.sh: build the conformance adapter and run the
# registered "structure_api" suite from conformance.SuiteManifest, which
# executes the real dual-backend canonical REST application-structure endpoint
# cases over HTTP — environment/namespace/language creation and ordered listing
# with revision metadata (DOM-004/005/006, DOM-011), single-resource reads,
# display-name updates, reorders, set-source-locale, truthful structureRevision
# on empty and non-empty collections, concurrent same-key single-flight,
# replay, payload-mismatch 409, expiry 410, duplicate-slug recorded 409 replay,
# structure-DELETE route absence, unauthenticated 401, grant-independent
# validation, unknown-application 404, audit evidence, combined-mount route
# coexistence, multi-application listing correctness, and the bounded
# round-trip listing pin — against the current production migrations under
# every selected backend leg and writes the common verification envelope.

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root_dir"

suite="${I18N_CONFORMANCE_SUITE:-${I18N_SUITE_SELECTOR:-structure_api}}"
summary_file="${I18N_CONFORMANCE_SUMMARY_FILE:-${I18N_SUMMARY_FILE:-}}"
go_binary="${I18N_CONFORMANCE_GO_BINARY:-${I18N_GO:-go}}"

if [[ "$suite" != "structure_api" ]]; then
  echo "error: structure_api wrapper expected suite structure_api, got $suite" >&2
  exit 2
fi
if [[ -z "$summary_file" ]]; then
  echo "error: I18N_CONFORMANCE_SUMMARY_FILE or I18N_SUMMARY_FILE is required" >&2
  exit 2
fi

mkdir -p "$root_dir/.tmp"
work_dir="$(mktemp -d "$root_dir/.tmp/conformance-structure_api.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/conformance" ./cmd/conformance
set +e
"$work_dir/conformance" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
