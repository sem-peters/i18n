#!/bin/sh
set -eu
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../../.." && pwd)
perl "$ROOT/docs/contract/tests/validate-contract.pl" "$@"
perl "$ROOT/docs/contract/tests/validate-deletion-confirmation.pl" "$@"
exec perl "$ROOT/docs/contract/tests/validate-cli-device-token.pl" "$@"
