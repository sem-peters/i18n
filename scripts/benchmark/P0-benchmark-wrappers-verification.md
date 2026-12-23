# P0 benchmark wrapper verification

Date: 2026-12-22  
Scope: `scripts/benchmark/**` and `cmd/benchmarkreport/**` only. No plan checkbox or requirement-completion marker was changed.

## Integrity statement

No real SQLite or PostgreSQL benchmark, product server, reference hardware run, or performance acceptance run was performed. The native `benchmark_smoke` targets are synthetic doubles. Synthetic native `valid` results become common `not_implemented` envelopes with `result.outcome="mechanics_completed"`, `acceptance_eligible=false`, and `performance_status="not_measured"`; they never become `passed`.

The default dataset wrapper invokes full reference mode (no `-smoke`). Native dataset `valid` or `reference_shape_confirmed=true` is not sufficient for common `passed`: the adapter independently requires dataset-content validity, 20,000,000 present/non-empty values, 100 application-environments of 200,000 values, 5,000 namespace fetches of 4,000 values, a valid 4,000-value read view, matching normative-profile evidence, and confirmed product CJSON schema/codec/read-view evidence. Current product evidence is blocked, so current full-dataset results are non-pass.

The supplied PostgreSQL DSN was not used: the current dataset command is generator-only and the native smoke command explicitly uses synthetic adapter labels and has no real DSN integration. Passing a DSN would not create real backend evidence. No wrapper contains a fixed port or claims a real database connection.

## Files

- `scripts/benchmark/common.sh`: retained-evidence directory, actual `go run` invocation, common-summary validation, and safe permissions.
- `scripts/benchmark/dataset_validation.sh`: full reference default; explicitly named `SMOKE=1` developer option.
- `scripts/benchmark/benchmark_smoke.sh`: synthetic mechanics wrapper with truthful non-pass adaptation.
- `scripts/benchmark/wrapper_identity_test.sh`: wrong-suite and expected-identity regression test.
- `cmd/benchmarkreport/main.go`: CLI and common-envelope output.
- `cmd/benchmarkreport/adapter.go`: native identity/status adaptation and independent acceptance checks.
- `cmd/benchmarkreport/evidence.go`: raw-file paths, sizes, and SHA-256 verification.
- `cmd/benchmarkreport/redact.go`: secret, credential, and DSN redaction in the common envelope.
- `cmd/benchmarkreport/adapter_test.go`: focused adapter and regression tests.
- `cmd/benchmarkreport/testdata/dataset-mixed-evidence.json`: verbatim coordinator fixture, 1,254,169 bytes, SHA-256 `9e6e223ae5555d846e5c74dc4463a31a57145aa6d44861edc4df3546c6d5eba9`.
- `cmd/benchmarkreport/testdata/benchmark-profile-v1.json`: profile fixture used by the mixed-evidence test, SHA-256 `e027147929c744f4ed3dca14f91d3b10fe654ad146cf9ca9c8537369b8603677`.

The wrapper scripts are mode `0700`. Direct summaries and retained evidence files are mode `0600`; created evidence directories are mode `0700`. Native reports, stdout/stderr, command records, namespace JSON, raw NDJSON/artifacts, adapter output, and common summaries are retained rather than deleted. `I18N_EVIDENCE_DIR` selects the evidence parent; each run receives a unique child directory. `I18N_SUMMARY_FILE`, `I18N_SUITE_KIND`, and `I18N_SUITE_SELECTOR` follow the existing run-suite contract.

## Static and focused Go verification

Final combined command:

```bash
gofmt -w cmd/benchmarkreport/*.go && \
  GOFLAGS=-mod=readonly go test -run '^$' ./cmd/benchmarkreport && \
  GOFLAGS=-mod=readonly go test -race -count=1 -timeout=180s ./cmd/benchmarkreport && \
  GOFLAGS=-mod=readonly go vet ./cmd/benchmarkreport && \
  .tmp/tools/golangci-lint run --config .github/golangci.yml ./cmd/benchmarkreport/... && \
  bash -n scripts/benchmark/*.sh && \
  shellcheck scripts/benchmark/*.sh
```

Result: exit `0`.

- Compile-only: `ok github.com/sempeters/i18n/cmd/benchmarkreport 0.001s [no tests to run]`.
- Race: `ok github.com/sempeters/i18n/cmd/benchmarkreport 1.883s`.
- Vet: exit `0`, no output.
- golangci-lint v2.16.0: `0 issues.`
- `bash -n` and shellcheck: exit `0`, no output.

A separate verbose race run exited `0` (`1.850s`) and passed all of these tests:

- `TestAdaptNativeValidSynthetic/benchmark_smoke`
- `TestAdaptNativeValidSynthetic/dataset_SMOKE`
- `TestAdaptReferenceValid`
- `TestAdaptReferenceValid/missing_product_confirmation_is_not_implemented`
- `TestAdaptMixedFullDatasetReportCannotPass`
- `TestAdaptNativeFailure`
- `TestAdaptMalformedJSONWritesFailedEnvelope`
- `TestAdaptWrongBackendOrIdentity`
- `TestAdaptRedactsSecretsAndDSNs`

The reference-valid test is a constructed adapter fixture with explicit profile/product evidence; it is not real product or backend acceptance evidence. The redaction test also verifies that the raw native file remains unchanged while the published common envelope redacts secrets/DSNs and preserves safe requirement IDs and limitations.

## Direct synthetic wrapper results

> **Historical identity note (2026-12-22):** the four validation examples below originally ran before identity flags were mandatory and produced the recorded historical validation exit `0`. They are now shown in the current required identity-aware form; no wrapper, adapter, or validation outcome has been rewritten. All four retained summaries were revalidated with these explicit identities during the final documentation audit, and each fresh validation also exited `0`. See the documentation identity audit at the end of this report.

### Dataset `SMOKE=1`

```bash
I18N_SUMMARY_FILE=/tmp/opencode/benchmark-wrapper-dataset-smoke/summary.json \
I18N_EVIDENCE_DIR=/tmp/opencode/benchmark-wrapper-dataset-smoke/evidence \
SMOKE=1 scripts/benchmark/dataset_validation.sh

go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite dataset_validation \
  --file /tmp/opencode/benchmark-wrapper-dataset-smoke/summary.json --exit-code 1
```

Result: wrapper exit `1` (the adapter's non-pass exit survives `go run` as exit `1`); independent summary validation exit `0`. Native command exit was `0` and native status was `valid`. Common result:

- `status="not_implemented"`, error code `acceptance_smoke_only`;
- `result.outcome="mechanics_completed"`;
- `acceptance_eligible=false`, `performance_status="not_measured"`, `reference_evidence=false`;
- native raw report SHA-256 `f697852d3f64c710e9ea060edd8d0f2745aa9955a3b45ae465e6fc9cddcf35ca`;
- retained evidence: `/tmp/opencode/benchmark-wrapper-dataset-smoke/evidence/dataset_validation.YiOj27xi`.

### Synthetic benchmark smoke

```bash
I18N_SUMMARY_FILE=/tmp/opencode/benchmark-wrapper-smoke/summary.json \
I18N_EVIDENCE_DIR=/tmp/opencode/benchmark-wrapper-smoke/evidence \
  scripts/benchmark/benchmark_smoke.sh

go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite benchmark_smoke \
  --file /tmp/opencode/benchmark-wrapper-smoke/summary.json --exit-code 1
```

Result: wrapper exit `1`; independent summary validation exit `0`. Native command exit was `0`, native status `valid`, and native `synthetic=true`. Common result:

- `status="not_implemented"`, error code `synthetic_acceptance_not_implemented`;
- `result.outcome="mechanics_completed"`;
- `acceptance_eligible=false`, `performance_status="not_measured"`, `reference_evidence=false`;
- common backend identities are `synthetic-postgres` and `synthetic-sqlite`, both `not_implemented`, with `real_backend=false`;
- 19 hashed artifact entries and the raw artifact directory were retained under `/tmp/opencode/benchmark-wrapper-smoke/evidence/benchmark_smoke.f7bhZ3Ju`.

This is mechanics evidence only, not real SQLite/PostgreSQL or performance passage.

## Mixed full-dataset regression: native valid cannot pass

Direct command:

```bash
go run ./cmd/benchmarkreport \
  -expected-kind benchmark -expected-suite dataset_validation \
  -native-report cmd/benchmarkreport/testdata/dataset-mixed-evidence.json \
  -profile-file cmd/benchmarkreport/testdata/benchmark-profile-v1.json \
  -summary /tmp/opencode/benchmarkreport-mixed-final/summary.json \
  -native-exit-code 0 \
  -command 'go run ./cmd/benchmark dataset_validation'

go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite dataset_validation \
  --file /tmp/opencode/benchmarkreport-mixed-final/summary.json --exit-code 1
```

Result: adapter exit `1`; summary validation exit `0`. The fixture has native `status="valid"`, `reference_shape_confirmed=true`, complete/valid dataset content, 20,000,000 values, 100 environment scopes, and 5,000 namespace scopes, but `sustained_read_view.content_valid=true`, `sustained_read_view.valid=false`, `product_schema_status="not_confirmed"`, and `acceptance_eligible=false`.

Common result: `status="failed"`, `result.outcome="reference_acceptance_failed"`, `acceptance_eligible=false`, and `performance_status="not_measured"`. It preserves the exact native SHA-256 `9e6e223ae5555d846e5c74dc4463a31a57145aa6d44861edc4df3546c6d5eba9` and all three product blockers. Checks also reject the fixture's declared profile hash `a1e7d71f5d956809e9c4edd8a6cbade7485f88fde4e6a053267c16b5adbcce5f` because it differs from the supplied profile hash `e027147929c744f4ed3dca14f91d3b10fe654ad146cf9ca9c8537369b8603677`.

## Latest default full-dataset wrapper result

```bash
I18N_SUMMARY_FILE=/tmp/opencode/benchmark-wrapper-dataset-full-final/summary.json \
I18N_EVIDENCE_DIR=/tmp/opencode/benchmark-wrapper-dataset-full-final/evidence \
  scripts/benchmark/dataset_validation.sh

go run ./scripts/build/summarycmd validate \
  --expected-kind benchmark --expected-suite dataset_validation \
  --file /tmp/opencode/benchmark-wrapper-dataset-full-final/summary.json --exit-code 1
```

Result: wrapper exit `1`; summary validation exit `0`. The actual invoked command was:

```bash
go run ./cmd/benchmark dataset_validation \
  -namespace-json=/tmp/opencode/benchmark-wrapper-dataset-full-final/evidence/dataset_validation.FqwlKACF/namespace.json
```

The latest native owner state returned native exit `1`, `status="not_evaluated"`, and `status_scope="reference-acceptance-only-not-dataset-content"`. The common envelope is therefore `failed` with `result.outcome="native_failed"`, not `passed`. It still records full generated content evidence: 20,000,000 values, 100 environment scopes, 5,000 namespace scopes, and `sustained_read_view.content_valid=true`. It also preserves `sustained_read_view.valid=false`, `product_schema_status="not_confirmed"`, `acceptance_status="not_evaluated"`, and the three product-evidence blockers.

Latest native report SHA-256: `d163129845e1253c19b182c1b5d0bc777721fcb932874b2e1bf5e56a2bbe149e`.  
Common summary SHA-256: `49bf0c788ced3b5414b5b9b5a2fdb93f0831a63a0ac730b2ad12774c0a803f8b`.  
Retained evidence: `/tmp/opencode/benchmark-wrapper-dataset-full-final/evidence/dataset_validation.FqwlKACF`.

The latest native report declares profile hash `e027147929c744f4ed3dca14f91d3b10fe654ad146cf9ca9c8537369b8603677`, matching the current profile file. The older mixed fixture's profile-hash mismatch remains a regression case; it is not described as a blocker in this latest run.

## Remaining blockers and summary API needs

1. **Product acceptance evidence:** the current native report still requires product CJSONv1 snapshot-schema evidence, codec-conformance evidence, and confirmed validation of the actual product canonical read view. Benchmark-owned deterministic JSON is explicitly not product CJSONv1 and cannot satisfy these blockers.
2. **Real backends/artifacts and performance:** real SQLite/PostgreSQL adapters, backend/version identity, product artifacts, reference hardware, and performance measurements remain unimplemented. Synthetic labels and raw smoke files do not satisfy them.
3. **Concurrent native state:** native dataset status changed during verification from content-only `valid` to reference-scoped `not_evaluated`. The adapter handles both without passing: the checked-in mixed `valid` fixture fails independent acceptance checks, and the latest `not_evaluated`/exit-1 report fails with its native blockers preserved.
4. **Common status vocabulary:** `i18n.verification-result.v1` currently has no `not_evaluated` or `mechanics_completed` common status. This increment therefore uses common `not_implemented` plus detailed `result.outcome="mechanics_completed"` for successful synthetic mechanics, and common `failed` plus `result.checks[].status="not_evaluated"` for blocked acceptance. Existing `summarycmd` validation requires a nonzero process exit for every non-passed envelope. An infrastructure owner may add an explicit non-acceptance status later, but must update process/status validation atomically; these wrappers must not be changed to exit zero or invent `passed`.
5. **Summary-package integration:** an earlier concurrent `scripts/build/summary` compile error was resolved by its owner. Final compile, race, vet, and lint commands above are clean; there is no remaining summary-package compile blocker in the recorded final run.

## Dispatcher identity addendum

Both independent `summarycmd validate` calls in `scripts/benchmark/common.sh` now pass:

```bash
--expected-kind benchmark --expected-suite "$expected_suite"
```

No dispatcher or `summarycmd` source was edited. The new `scripts/benchmark/wrapper_identity_test.sh` regression was run with:

```bash
TMPDIR=/tmp/opencode scripts/benchmark/wrapper_identity_test.sh
```

Result: exit `0`, with retained evidence at `/tmp/opencode/i18n-benchmark-identity-test.ab2rrpVe`. A direct call using `I18N_SUITE_SELECTOR=benchmark_smoke` against `dataset_validation.sh` exited `2` before native evidence creation and wrote `kind="benchmark"`, `suite="dataset_validation"`, `status="invalid_invocation"`, and error code `wrong_suite`. Validation with the correct expected identity passed; validation intentionally using `--expected-suite benchmark_smoke` failed with `invalid_summary: suite = "dataset_validation", want "benchmark_smoke"`.

Requested rechecks:

```bash
bash -n scripts/benchmark/*.sh
shellcheck scripts/benchmark/*.sh
GOFLAGS=-mod=readonly go test -run '^$' ./cmd/benchmarkreport
GOFLAGS=-mod=readonly go test -race -count=1 -timeout=180s ./cmd/benchmarkreport
GOFLAGS=-mod=readonly go vet ./cmd/benchmarkreport
.tmp/tools/golangci-lint run --config .github/golangci.yml ./cmd/benchmarkreport/...
```

Results: shell syntax and shellcheck exit `0`; compile-only exit `0`; race exit `0` (`1.885s` on the final rerun); vet exit `0`; golangci `0 issues`.

Direct smoke wrappers were rerun with explicit correct dispatcher identity and independent identity-aware validation. Both internal and external `summarycmd validate` calls accepted the resulting envelopes, so there is no identity-flag compatibility issue. However, both native commands were blocked by concurrent edits outside this ownership scope:

```text
benchmark/runner/sustained.go:468:95: not enough arguments in call to r.execute
benchmark/runner/sustained.go:529:7: r.recordWithType undefined
```

`GOFLAGS=-mod=readonly go test -run '^$' ./cmd/benchmark` independently reproduced those errors and exited `1`. Consequently, the latest direct wrapper results are truthful `failed` envelopes with error code `invalid_native_report`, not synthetic mechanics completion:

- Dataset smoke: `/tmp/opencode/benchmark-identity-dataset-smoke/summary.json`, wrapper exit `1`, retained evidence under `evidence/dataset_validation.y5qAcxQw`.
- Benchmark smoke: `/tmp/opencode/benchmark-identity-smoke/summary.json`, wrapper exit `1`, retained evidence under `evidence/benchmark_smoke.2VbXwIOZ`.

Both summaries remain mode `0600`, and native stdout/stderr plus command records are retained. The earlier successful synthetic non-pass results above remain historical evidence; they are not represented as results of these latest compile-blocked runs. The native runner owner must resolve the two compile errors before fresh mechanics evidence can be collected.

## Documentation identity audit

The four historical validation examples now use these actual identities:

- Dataset smoke: `--expected-kind benchmark --expected-suite dataset_validation`.
- Benchmark smoke: `--expected-kind benchmark --expected-suite benchmark_smoke`.
- Mixed full-dataset fixture: `--expected-kind benchmark --expected-suite dataset_validation`.
- Latest full-dataset wrapper: `--expected-kind benchmark --expected-suite dataset_validation`.

Documentation checks run:

```bash
perl -ne 'if (/^go run \.\/scripts\/build\/summarycmd validate/) { $count++; $seen=1; $kind=0; $suite=0; next } if ($seen && /--expected-kind benchmark/) { $kind=1 } if ($seen && /--expected-suite (dataset_validation|benchmark_smoke)/) { $suite=1 } if ($seen && /^$/) { die "anonymous validation example\n" unless $kind && $suite; $seen=0 } END { die "unterminated validation example\n" if $seen; die "expected four validation examples, got $count\n" unless $count == 4; print "documentation identity check: 4/4 validation examples include expected kind and suite\n"; }' scripts/benchmark/P0-benchmark-wrappers-verification.md
perl -ne 'BEGIN { $fence=chr(96) x 3 } $fences++ if /^\Q$fence\E/; END { die "unbalanced Markdown fences\n" if $fences % 2; print "documentation fence check: balanced ($fences fences)\n"; }' scripts/benchmark/P0-benchmark-wrappers-verification.md
```

Final documentation-check result: exit `0` for both checks; `4/4` historical validation examples contained the actual expected kind and suite, and all `22` Markdown fences were balanced.

Production-caller audit under `scripts/**/*.sh` found no remaining anonymous production caller:

- `scripts/benchmark/common.sh` has two validation calls, both with `--expected-kind benchmark --expected-suite "$expected_suite"`.
- `scripts/build/run-suite.sh` has one validation call with `--expected-kind "$kind" --expected-suite "$selector"`.
- `scripts/benchmark/wrapper_identity_test.sh` has identity flags on both calls; its wrong-suite case is an intentional negative identity test, not an anonymous caller.

Fresh identity-aware revalidation of all four retained summaries was run after updating the examples. Each command exited `0` and wrote its compact validated envelope to the corresponding `validated-identity-doc.json` beside the retained summary. This confirms the documented validation outcomes without changing any wrapper or adapter result.

An earlier recheck during a concurrent summary-owner edit stopped at `scripts/build/summary/summary.go:179:22: envelope.validatePassedEvidence undefined`. That external compile blocker was resolved before the final successful rechecks. Final `GOFLAGS=-mod=readonly go test -run '^$' ./scripts/build/summarycmd` exited `0`. No `summarycmd` or `summary.go` file was edited.

## Real reference-evidence policy addendum

Option (a) was implemented: a complete valid reference fixture, not a relaxed incomplete-fixture expectation. `cmd/benchmarkreport/reference.go` now requires exact real `sqlite` and `postgres` legs, clear measured acceptance metadata, non-synthetic identities, reference dataset identity, positive raw metrics, and independently verified per-leg NDJSON artifacts. `cmd/benchmarkreport/adapter.go` promotes those legs only after all shape/profile/product/backend checks pass. Missing evidence remains `not_implemented` or `failed`; synthetic and `not_measured` legs cannot pass.

`cmd/benchmarkreport/adapter_test.go` now checks exact backend order and identity, `real_backend=true`, `synthetic=false`, `acceptance_eligible=true`, `acceptance_status="passed"`, `performance_status="measured"`, `reference_evidence=true`, positive operation/p95 metrics, two raw samples per leg, and exact per-leg artifact paths/bytes/SHA-256. Negative subtests preserve missing-product `not_implemented` and synthetic/`not_measured` rejection. `TestAdaptMixedFullDatasetReportCannotPass` and the verbatim mixed fixture were not weakened.

Reusable constructed fixtures were added at `cmd/benchmarkreport/testdata/reference-valid.json`, `sqlite-reference.ndjson`, `postgres-reference.ndjson`, and `snapshot-v1.schema.json`. The reference JSON SHA-256 is `248039593c84d9776f26e8b63e5add5350965ce780a1c3d23d5af5d34b0aba7a`. SQLite raw SHA-256 is `fda0a747cb4e2cf17f3cdd222ad93b11b423e195204eee10cb65d5436938ebc7` (175 bytes, two NDJSON records); PostgreSQL raw SHA-256 is `ff9e9f8ef8a9f90f08088f41a8dbe376ee4f193f631ad2366a5913f7ffb55131` (179 bytes, two NDJSON records). These are constructed valid-adapter fixtures, **not new executions against real databases and not new performance measurements**. Actual wrapper reports that lack real dual-backend evidence remain non-pass.

Direct reference fixture command: `go run ./cmd/benchmarkreport -expected-kind benchmark -expected-suite dataset_validation -native-report cmd/benchmarkreport/testdata/reference-valid.json -profile-file cmd/benchmarkreport/testdata/benchmark-profile-v1.json -summary /tmp/opencode/benchmarkreport-reference-direct/summary-latest.json -native-exit-code 0 -command 'go run ./cmd/benchmark dataset_validation'`. Result: adapter exit `0`; identity-aware `summarycmd validate` exit `0`; common `status="passed"`, `acceptance_eligible=true`, `acceptance_status="passed"`, `performance_status="measured"`, `reference_evidence=true`, with exactly one passed real `sqlite` and one passed real `postgres` leg. Summary SHA-256: `ea1a9876216bfc5525497d603893f8551549c3d5b9fef30da67a0bb0742165fe`. This pass validates adapter behavior on the constructed fixture only.

Direct mixed command: `go run ./cmd/benchmarkreport -expected-kind benchmark -expected-suite dataset_validation -native-report cmd/benchmarkreport/testdata/dataset-mixed-evidence.json -profile-file cmd/benchmarkreport/testdata/benchmark-profile-v1.json -summary /tmp/opencode/benchmarkreport-mixed-latest/summary-latest.json -native-exit-code 0 -command 'go run ./cmd/benchmark dataset_validation'`. Result: adapter exit `1`; identity-aware validation exit `0`; common `status="failed"`, `outcome="reference_acceptance_failed"`, `acceptance_eligible=false`, `performance_status="not_measured"`, and no promoted backends. Native fixture SHA-256 remains `9e6e223ae5555d846e5c74dc4463a31a57145aa6d44861edc4df3546c6d5eba9`; summary SHA-256 is `78b1a7cf2d2909943ec9244c7cf69415c278be96911851921578b3716eff30cd`.

Final owned checks after the real-backend metadata hook landed: `GOFLAGS=-mod=readonly go test -run '^$' ./cmd/benchmarkreport` exited `0`; `GOFLAGS=-mod=readonly go test -race -count=1 -timeout=180s ./cmd/benchmarkreport` exited `0` (`2.154s`); `GOFLAGS=-mod=readonly go vet ./cmd/benchmarkreport` exited `0`; and `.tmp/tools/golangci-lint run --config .github/golangci.yml ./cmd/benchmarkreport/...` reported `0 issues`. Focused verbose reference/synthetic/mixed tests all passed. `GOFLAGS=-mod=readonly go test ./scripts/build/summary` also exited `0`. The external `scripts/build/summarycmd` package still has two outdated passed-fixture tests (`TestEmitAndValidatePassedEnvelope` and `TestValidateRejectsPassedEnvelopeWithFailedProcess`) that lack the newly required real backend; no owner file was edited to suppress them.
