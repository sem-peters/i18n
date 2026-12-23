#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=scripts/benchmark/common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

benchmark_init dataset_validation

native_arguments=("-namespace-json=$evidence_dir/namespace.json")
case "${SMOKE:-0}" in
  0)
    # Default is the full 20-million-value reference mode. No -smoke flag.
    ;;
  1)
    # Developer mechanics only. The adapter returns not_implemented/nonzero.
    native_arguments+=("-smoke")
    ;;
  *)
    benchmark_early_error invalid_invocation invalid_smoke_option "SMOKE must be unset, 0, or 1; SMOKE=1 is non-acceptance developer smoke" 2 dataset_validation
    ;;
esac

benchmark_run_native "${native_arguments[@]}"
adapter_arguments=("-profile-file=$root_dir/docs/contract/benchmark-profile-v1.json")
if [[ -f "$evidence_dir/namespace.json" ]]; then
  adapter_arguments+=("-evidence-file=$evidence_dir/namespace.json")
fi
benchmark_adapt "${adapter_arguments[@]}"
