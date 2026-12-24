#!/usr/bin/env bash
set -euo pipefail

# Executable mapping for `make security SUITE=exact_replace`
# (P4-007, REQ API-005, API-008, AUTH-003, DFF-004, DFF-005, DFF-006, DFF-007,
# RT-003). Mirrors scripts/security/diff_receipts.sh: build the security suite
# adapter and run the registered "exact_replace" suite from
# conformance.SuiteManifest — the same cases the conformance adapter runs,
# emitted with kind "security" (the summary envelope's suite name must equal
# the SUITE selector, so both wrappers run the one registered suite under
# their own evidence kind — ADR-0056) — which prove the P4-007 exact-replace
# security boundaries on both required backends against the current production
# migrations: authorization attacks (no grants, read-only grants,
# cross-application grants, revocation between preview and apply → in-tx
# abort-without-recording with the same-key retry semantics), receipt attacks
# (forged/tampered/expired/wrong-operation/wrong-target/wrong-scope), and
# idempotency attacks (concurrent same-key single-flight, payload mismatch
# including receipt-token variation, expiry) — all asserting zero row deltas
# on rejection — plus the golden apply/rollback/retry matrix, the no-op event
# shape, failure injection, concurrent-edit invalidation, bounded-memory
# evidence, and the HTTP wire contract. Writes the common verification
# envelope with kind "security".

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
work_dir="$(mktemp -d "$root_dir/.tmp/security-exact_replace.XXXXXX")"
trap 'rm -rf "$work_dir"' EXIT

"$go_binary" build -buildvcs=false -o "$work_dir/securitysuite" ./cmd/securitysuite
set +e
# Run the suite's inner `go test` with the race detector and a bounded
# timeout. The securitysuite adapter also carries the flags directly on its
# own command line; the GOFLAGS export covers the general mechanism and any
# adapter that only honors the environment: a data race fails the leg and a
# hung suite fails within the bound instead of blocking the verification
# forever.
GOFLAGS="-race -timeout=20m ${GOFLAGS:-}" "$work_dir/securitysuite" -suite "$suite" -summary "$summary_file"
status=$?
set -e
exit "$status"
