#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=scripts/benchmark/common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"
# shellcheck source=scripts/benchmark/reference_large_common.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/reference_large_common.sh"

benchmark_init reference_exact_replace
reference_large_run reference_exact_replace
