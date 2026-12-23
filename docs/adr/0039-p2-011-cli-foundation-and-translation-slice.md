# ADR 0039: P2-011 CLI foundation and translation slice (i18nctl)

- **Status:** Decided (P2-011 implementing agent, 2026-12-23). Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Date:** 2026-12-23
- **Requirements:** CLT-002, CLT-003, CLT-004, CLT-005, API-008
- **Tasks/Evidence:** P2-011. Depends on P1-004, P2-004 (API keys), P2-009 (canonical translation endpoints), all complete. API-008 (contributions; case-level evidence also tags API-001, DOM-009, DOM-012, AUTH-003).

## Context

P2-011 delivers the CLI foundation and translation slice: the native `i18nctl` client for the i18n control plane. The plan text assigns this task **CLI-only identity behavior** — native login/logout/status/profile and token-storage behavior against public contracts, explicitly **no server identity/HTTP handlers** (those routes remain P2-001-owned per ADR-0021 section 1). The translation commands must use the canonical P2-009 endpoints, authenticate with P2-004 API keys, supply ULID idempotency keys for every mutation, and handle the API-008 replay/409/410 semantics.

The controlling architectural constraint is ADR-0002's public-client boundary, enforced by `tests/architecture/import_graph_test.go`: **the CLI must use public client contracts, not server internals** — `cmd/i18nctl` must not import `internal/` server packages. The target dependency direction is `cmd/i18nctl -> public client -> generated public types`.

## Decisions

### 1. A new self-contained public client package `api/client`

The HTTP client, contract types, ULID codec, and error classification live in a new public package **`api/client`** (standard library only), the "public client" boundary ADR-0002 anticipated. Because neither `cmd/i18nctl` nor `api/client` may import `internal/` packages, the package implements its own:

- **ULID codec** (`ulid.go`): byte-compatible with the server's `internal/idempotency` encoder (same Crockford base32 alphabet, same 48-bit-millisecond + 80-bit-entropy layout, same strict canonical validation — lowercase and I/L/O lookalikes rejected rather than normalized). `NewULID(now)` generates keys; `ValidateULID` predicts the server's 400 `invalid_idempotency_key` exactly so malformed caller keys fail client-side with a usage error before any round trip.
- **Contract types** (`types.go`): the error-v1 envelope, the translation-key/translation-value/translation-cell-page read resources, the mutation-result-v1 and idempotent-replay-v1 envelopes, and the closed list-filter set — mirroring `docs/contract/schemas/` and `api/openapi/v1/openapi.json`.
- **API-008 four-case classification** (`errors.go`): `ClassifyMutationResponse` implements the OpenAPI `x-api008-replay-contract` rendering model — pre-record rejection (error-v1, no `Idempotency-Replayed` header), first-execution success (`mutation-result-v1`, `Idempotency-Replayed: false`), first-execution recorded failure (error-v1 at the recorded status, `Idempotency-Replayed: false`), and replay (`idempotent-replay-v1` at the original status, `Idempotency-Replayed: true`; a replayed recorded failure surfaces as a classified `*Error` with `Replayed=true` so exit-code mapping stays uniform).
- **Deterministic exit codes** (CLT-004): 0 success, 1 unclassified, 2 usage, 3 unauthenticated (401), 4 permission denied (403), 5 not found (404), 6 conflict (409 incl. `idempotency_payload_mismatch` and `revision_conflict`), 7 gone (410 `idempotency_key_expired`), 8 validation failed (400), 9 rate limited (429), 10 server error (5xx), 11 network/transport failure.

The client generates a fresh ULID per mutation when the caller does not supply `--idempotency-key`; a caller-supplied key is strictly validated first. The client clock is injectable (`WithClock`) so conformance legs bind it to the leg's manual clock — production clients and servers maintain clock synchronization within the ADR-0012 accepted-skew bound, and the suite initially failing with `idempotency_clock_skew` when the clocks diverged is evidence the server's skew protection works.

### 2. `cmd/i18nctl` command tree over the public client

The cobra command tree (`cmd/i18nctl/`) maps onto the seven canonical P2-009 operations:

| Command | Operation | Idempotency |
|---|---|---|
| `get value --app --env --ns --key --locale` | `getTranslationValue` | read (no key) |
| `get key --app --env --ns --key` | `getTranslationKey` | read (no key) |
| `put value ... [--base-version N] [--idempotency-key ULID]` | `putTranslationValue` | ULID required |
| `put key ... [--idempotency-key ULID]` | `putTranslationKey` | ULID required |
| `list --app --env --ns [--locale --state --exact-key --key-prefix --limit --cursor --all]` | `listTranslationCells` | read (no key) |
| `delete value ... [--idempotency-key ULID]` | `deleteTranslationValue` | ULID required |
| `delete key ... [--idempotency-key ULID]` | `deleteTranslationKey` | ULID required |

Client-side grammar validation (slug/key/locale patterns mirroring `common-v1.schema.json`) fails with exit 2 before any network call; the server re-validates identically (grant-independent 400). `list --all` follows cursor pagination automatically (CLT-004 automatic pagination) with a repeated-cursor defense. `--output ndjson` renders one compact JSON object per line for lists; the default is stable JSON. Values can be read from stdin (`--value-stdin`) so scripted writes never require value content in command-line arguments.

### 3. Named profiles with 0600 protected token storage (CLT-005)

- **Config directory** `<configDir>` (default `$I18NCTL_CONFIG_DIR` or `~/.config/i18nctl`) is enforced **0700**; the config file `config.json` and every token file are enforced **0600**, written atomically (temporary file + rename) so a credential file is never observable with looser permissions.
- **Secrets never live in the config file and are never command-line arguments** (CLT-004): `login` reads the API key from stdin (`--api-key-stdin`) or an environment variable (`--api-key-env VAR`); ephemeral use reads `I18N_API_KEY`. Token files live under `<configDir>/tokens/<profile>.json`.
- **Stable output is the redacted `cli-token-output-v1` shape** (`docs/contract/schemas/cli-token-output-v1.schema.json`): `kind` (`cli-token-status`/`cli-token-logout`/`cli-token-reauthentication`/`cli-token-logout-pending`), `state`, `authenticated`, `secretRedacted: true`, and non-secret expiries only. Tests pin that no raw secret appears in any command output.
- **Profile names** match `^[a-z0-9][a-z0-9_-]{0,63}$` (the schema's maxLength 64), are never server identity subjects, and never share token caches (ADR-0021 section 5.3).

### 4. Identity-flow boundary: API keys work today; user token flows await P2-001

Per ADR-0021 section 1, the server routes for the CLI variant of `localLogin`, the OIDC device flow, token refresh/revocation, and CLI status are **P2-001-owned and contract-only** (`x-deferred-until: P2-001`) until that task lands. This task therefore implements:

- **API-key profiles fully** — `login`/`logout`/`status`/`profile` against the P2-009 surface today. API-key logout is a local credential erase (API keys are revoked through the server's API-key administration surface, not a CLI token revocation); a repeated logout is a local no-op.
- **Token-family flows structured but gated** — for `local`/`oidc-device` profiles the CLI emits the contracted `cli-token-logout-pending`/`cli-token-reauthentication` documents rather than inventing a private protocol or falsely claiming server revocation (ADR-0021 section 5.4: network/5xx uncertainty never claims logout). When P2-001 activates the server routes, the client methods bind to them without a storage-format change.

### 5. Verification evidence

- **Unit tests** (`api/client/`, `cmd/i18nctl/`): ULID round-trip/boundaries/uniqueness, four-case classification for every case, exit-code mapping, error-envelope fail-closed decoding, profile/token storage permissions (0700/0600 pinned by `os.Stat`), credential resolution (file and environment backends), login/logout/status/profile command behavior, secret-leak scans on output, and translation commands against a mock server.
- **Conformance suite `cli_translation_slice`** (`conformance/cli_translation_slice_suite.go`, registered in `conformance.SuiteManifest`, conformance wrapper `scripts/conformance/cli_translation_slice.sh`): runs the **public client package** against the **real** P2-009 handler stack (translationapi behind the reqscope Authenticator) over real HTTP via httptest, with real API-key credentials, real grants, and the real API-008 idempotency primitive, on **both SQLite and PostgreSQL** legs. Seven cases: `native_identity` (valid/unknown/absent credential), `translation_commands` (full CRUD lifecycle with missing-versus-empty), `write_idempotency` (same-key replay, payload-mismatch 409, recorded-conflict replay, client-side key validation), `expiry_410` (retention-expiry 410 boundary with no re-execution), `stable_json_ndjson` (envelope shapes, fixed messages, request-ID survival, real NDJSON framing with cursor trailer), `structured_error_exit_mapping` (403/404 exit codes), `pagination_through_client` (manual cursor walk equals automatic `ListAll`).
- **Workflow Verify commands (round-1 MAJOR-5).** The three plan-named Verify commands now dispatch and pass through a dedicated adapter `cmd/clisuite` (mirrors `cmd/securitysuite`'s per-backend-leg mechanics, parameterized by kind via `I18N_SUITE_KIND`) and standalone wrapper scripts: `make e2e SUITE=cli_translation_slice` (`scripts/e2e/cli_translation_slice.sh`), `make e2e SUITE=cli_write_idempotency` (`scripts/e2e/cli_write_idempotency.sh`, suite `conformance/cli_workflow_suites.go` — replay/payload-mismatch, expiry-410 no-reexecution, concurrent single-flight), and `make security SUITE=cli_auth` (`scripts/security/cli_auth.sh`, same file — api_key, credential_revocation, protected_storage). Each writes the common verification envelope (kind e2e/security) with real per-backend legs. The wrappers are deliberately standalone; `scripts/e2e/common.sh` is not used because it requires a node runtime and a `suites.tsv` manifest this repository does not provide.
- **Contract validators**: all three Perl validators (`docs/contract/tests/run.sh`) pass unchanged — the CLI adds no OpenAPI operations and changes no contract artifact.

## Consequences

- `cmd/i18nctl` gains the full translation slice and profile/auth foundation; the architecture test's `cmd/i18nctl -/-> internal/` prohibition holds (verified by `tests/architecture`).
- The `api/client` package is the reuse point for future CLI commands (P3-007 bulk workflows, P4-009 diff/copy/replace, P5-007 sync, P6-012 auto-translation) and the public-client boundary ADR-0002 describes; generated types (CLT-002 "shares generated types with the SPA") land under this boundary when generation is scheduled.
- The e2e/security suite registrations in `scripts/build/summary/policy.go` are fully wired (round-1 MAJOR-5): `cli_translation_slice` (KindE2E) and `cli_write_idempotency` (KindE2E) and `cli_auth` (KindSecurity) each have a standalone wrapper script and a registered suite whose case names align with the policy registration; `cmd/clisuite` produces the validated envelope.
- **Blocked scope (round-1 MAJOR-8).** User token flows — local login, OIDC device flow, token expiry/refresh, and server-backed revocation/status — remain blocked on P2-001 server activation per ADR-0021 and implementation-plan addendum §8 ("Sole remaining contract blocker": the CLT-005 device/token endpoint and state-machine contract is not fully assigned). The P2-011 done-when text names these flows, but they are **externally blocked, not CLI defects**: the server routes are contract-only (`x-deferred-until`) until the owning server task lands. This ADR marks them blocked-scope rather than claiming them complete; reconciling the plan's done-when wording with addendum §8 is a coordinator plan-text action (the plan and addendum are coordinator-governed). The `cli_auth` Verify command therefore covers the implementable subset (API-key authn, credential revocation, protected storage) and the policy registration lists only those cases. For `local`/`oidc-device` profiles the CLI emits the contracted `cli-token-logout-pending`/`cli-token-reauthentication` documents rather than falsely claiming a server revocation (ADR-0021 section 5.4).
- OS-keyring storage is named in the contract enum but not implemented in this pure-Go slice; `file-0600` is the storage backend of record (the `os-keyring` enum value is reserved). A keyring backend is a candidate follow-up.

## Round-1 review dispositions (2026-12-23)

The first round of six independent reviews returned 1 PASS / 5 FAIL. All eight
consolidated majors and the consolidated minors are dispositioned below; each
was verified by re-running the referenced behavior before and after the fix.

### Majors

- **MAJOR-1 — Exit-code misclassification (cobra/usage errors exited 11).**
  Fixed. All cobra/usage errors now route through `usageError` (exit 2) with
  the real `err.Error()` preserved; `output.go writeError` wraps non-`*client.Error`
  causes as `CodeLocalInvalidArgument` instead of dropping them into a generic
  `internal_error`. Verified: `frobnicate`, `--bogus`, missing-flag, `profile use
  ghost`, and `--output table` all exit 2 with the actual message.
- **MAJOR-2 — `login` reported `authenticated: true` with no server round-trip.**
  Fixed. `login` now calls `client.VerifyCredential` (a probe against a
  credential-gated path) before storing: 401 → rejected (exit 3, nothing
  stored), transport error → unknown (exit 11, nothing stored), any other HTTP
  status → authenticated. The token is stored before profile metadata with
  rollback on metadata failure. A dead server or revoked key no longer yields a
  success document.
- **MAJOR-3 — `--output table` accepted but silently emitted JSON.** Fixed.
  `parseOutputFormat` rejects `table` (exit 2) until a renderer exists, and
  `--output ndjson` is rejected on non-list commands via a command annotation
  checked in `PersistentPreRunE`. Help text no longer advertises `table`.
- **MAJOR-4 — Architecture prohibition did not cover `api/client`.** Fixed.
  `tests/architecture/import_graph_test.go` now prohibits `internal/` imports
  from both `within(cmd/i18nctl)` and `within(api/client)` (was `==`, so
  subpackages escaped), with a 14-case `TestProhibitedEdge_PublicClientBoundary`.
- **MAJOR-5 — All three plan-named Verify commands failed at dispatch.** Fixed.
  Added `cmd/clisuite` (kind-parameterized per-backend-leg adapter), the
  `cli_write_idempotency` and `cli_auth` suites, three standalone wrapper
  scripts, and `policy.go` registrations (case lists aligned to the actual
  suites). All three `make` commands now exit 0 with a validated passed envelope
  on both backends.
- **MAJOR-6 — CLI stderr envelope violated the normative error-v1 schema.**
  Fixed via option (a): published `docs/contract/schemas/cli-error-v1.schema.json`
  (kind `cli-error`, status 0|100-599, requestId ""|ULID, optional `replayed`)
  and registered the four CLI-local codes (`invalid_argument`, `network_error`,
  `invalid_response`, `cli_internal_error`, scope `cli-local`) in
  `docs/contract/error-codes-v1.json`. The envelope is built from struct types,
  not `map[string]any`.
- **MAJOR-7 — NDJSON output unbuffered (173x slower).** Fixed. NDJSON rendering
  moved into `api/client/ndjson.go` `WriteCellNDJSON`, which wraps the sink in a
  `bufio.Writer` and encodes each cell through a single `json.Encoder` before one
  final `Flush` (round-2 NEW-m6: the round-1 text inaccurately described this as
  `Write`+`WriteByte`; the implementation is encoder-based); this also fixed the
  dropped pagination cursor
  (cursor-trailer line) and the `[]Cell`→`[]any` boxing.
- **MAJOR-8 — Done-when-named identity flows not delivered.** Reconciled as
  blocked-scope (see Consequences): local login / OIDC device / token refresh
  are externally blocked on P2-001 server activation (ADR-0021, addendum §8),
  not CLI defects. Documented here and in `docs/operations.md`; the plan-text
  wording reconciliation is flagged as a coordinator action.

### Minors (consolidated)

- **UX:** help no longer advertises nonexistent `profile add`; `profile
  remove`/`use` on a nonexistent profile exit 2 consistently; CLI-local output
  kinds registered in `cli-output-v1.schema.json` (see below); NDJSON list emits
  the `nextCursor` trailer; `--value`/`--value-stdin` are mutually exclusive
  (usage error); `maxStdinValueBytes` is exactly 1 MiB (raw stdin is the value);
  `login --server` renamed `--login-server` (no longer shadows persistent
  `--server`); `stable_json_ndjson` gained real NDJSON assertions;
  shell-completion-disable and exit-code-1-reachability documented; `status`
  env-fallback vs file-0600 inconsistency fixed; stdin read via
  `command.InOrStdin()`; token-store load verifies on-read file permissions.
- **Tests:** CLI grammar-validation tests now assert exit 2 and no HTTP request
  (via `depsWithServer`), not vacuous `err != nil`; permission tests assert
  literal `0o700`/`0o600` rather than self-referential constants.
- **Spec:** `Example:` fields added to commands; through-client 410 evidence
  added (`expiry_410`); client-type fidelity audited (below); locale length
  bounds mirrored client-side in `cmd/i18nctl/validate.go`; `stable_json_ndjson`
  overpromise fixed; policy wiring aligned (MAJOR-5); `api/README.md` and
  `docs/operations.md` now document `api/client`/`i18nctl`; login stores the
  token before metadata.
- **Perf:** NDJSON buffered (MAJOR-7); `WriteCellNDJSON` takes `[]Cell`
  directly; `ListAll` preallocates; `PutValue` builds its body as a struct;
  `list --all` defaults to page size 1000; ULID codec gained shift-based
  encoding and partial-timestamp decode.
- **Quality:** exit-code mappings added for 412→6, 413/415→8, local
  `cli_internal_error`→1 (now reachable), `invalid_response`→10;
  `decodeErrorEnvelope` cross-checks embedded vs HTTP status (contradiction →
  `invalid_response`); `client.New` rejects non-loopback `http://`;
  hand-rolled `sortStrings`→`sort.Strings`; `execute()`/`newRootCommandWithDeps`
  share `newProductionDeps()`; clock injected via `deps.now`.
- **Coherence:** client-side locale validation mirrors the full server rules
  (slug 1-32, key 1-255, locale 2-95 with `und`/duplicate-variant semantics).

### Spec m5 — client-type fidelity audit (documented, no code change)

The round-1 "client types lossy vs schemas" minor was audited field-by-field
against the server renderers (`internal/api/translationapi/handler.go`) and the
translation service's `buildSummary`. The client types match the closed
translation-slice contract exactly: `translation-key`, `translation-value`,
`translation-cell`, `translation-cell-page`, `mutation-result-v1`,
`idempotent-replay-v1`, and `error-v1` all capture every emitted field, and the
server's own summary set is the closed `{resourceType, resourceId, state,
changeCounts}` the client mirrors. `Value *string` deliberately captures the
DOM-009 missing-vs-empty distinction. The one inherent property — decoding into
fixed structs silently drops unknown fields — is acceptable because the
schemas are closed (`additionalProperties: false`) and versioned
(`schemaVersion: 1`), so the server cannot add a field without a version bump.
No code change was warranted; the audit result is recorded here.

## Round-2 review dispositions (2026-12-23)

The second round returned 4 PASS / 2 FAIL. The two FAILing reviewers (quality,
coherence) independently confirmed one residual major that the four PASSing
reviewers missed because they only probed 401 and dead-server scenarios. All
confirmed items are dispositioned below; each fix is pinned by a new test.

### Confirmed major

- **MAJOR-2 residual — VerifyCredential false success on 403/5xx.** The round-1
  fix returned `(true, nil)` for ANY non-401 status, so a 403
  insecure_transport, a 500, a 503, or an SPA catch-all 404 all reported
  "authenticated: true" and persisted the credential without verifying it —
  violating ADR-0021 §5.3/5.4 (network/5xx uncertainty never claims a
  definitive auth state). Fixed: `VerifyCredential` now returns
  `(true, nil)` ONLY for a 2xx or a 404 carrying a contract-shaped error-v1
  envelope (both prove the handler was reached); `(false, nil)` for a
  definitive 401 rejection; and `(false, err)` — a classified `*Error`
  preserving the real status/code/retryable — for 403, 5xx, transport failure,
  and any other/unparseable status (fail closed). `login` returns that
  classified error as-is (no blanket network_error wrap) and stores nothing.
  Pinned by `TestVerifyCredentialFailsClosed` (api/client) and
  `TestLoginFailsClosedOnNonAuthenticatingProbeResponses` /
  `TestLoginSucceedsOnAuthenticatingProbeResponses` (cmd/i18nctl).

### Confirmed major (config-load misclassification)

- **Config-load failures misclassified as usage errors (exit 2).** A corrupt
  config.json made status/logout/get/put/list/delete exit 2 (invalid_argument)
  while profile list exited 1 for the same file. Fixed at the SOURCE in
  `configStore` (cleaner and more robust than fragile call-site wrapping):
  `load`/`save` I/O and corruption failures now return
  `CodeLocalInternalError` (exit 1); `ValidateProfileName` and
  "profile does not exist" remain genuine usage errors (exit 2) via
  `usageError`. Every configStore error is now a classified `*client.Error`,
  making the output.go invariant ("every RunE path returns *client.Error by
  construction") actually true. Pinned by
  `TestCorruptConfigIsInternalErrorNotUsage`.

### Minors

- **NEW-m2 (fresh-install schema-invalid token documents).** Fixed by omitting
  `authMethod`/`storageBackend` when no credential/profile config exists
  (`omitempty`) and relaxing `cli-token-output-v1.schema.json` to mark them
  optional — empty strings are never emitted because they violate the closed
  enums. Validated by the NEW-m5 schema test's fresh-install cases.
- **NEW-m3 (network_error retryable mismatch).** `NewLocalError` now derives
  `Retryable` from the code so it agrees with `error-codes-v1.json`
  (network_error→true; usage/contract/internal→false).
- **NEW-m4 (error-classification smells).** (a) stdout-write and NDJSON-flush
  failures are local I/O errors → `CodeLocalInternalError`, not
  `CodeLocalNetworkError`; (b) login surfaces the real VerifyCredential
  classification instead of wrapping every error as network_error; (c)
  `command.Help()` write failures are wrapped as `CodeLocalInternalError`
  (root, get/put/delete, profile parents) instead of misclassified exit 2.
- **NEW-m5 (no schema validation of emitted documents).** Added
  `cmd/i18nctl/schema_validation_test.go`: a focused JSON-schema-subset
  validator that reads the published schema files and validates the LIVE
  documents the command handlers emit (token status/logout incl. fresh-install,
  profile list/current/removed, cli-error usage + relayed), so schema
  regressions are caught by `go test`.
- **NEW-m6 (ADR doc inaccuracies).** Fixed here: the architecture boundary
  test is 14-case (not 13), and the MAJOR-7 bufio description now matches the
  encoder-based implementation.
- **Perf minor 1 (ListAll prealloc).** `ListAll` now sizes its preallocation
  from the first fetched page instead of a fixed 256 cap (mis-tuned against the
  --all page size of 1000).
- **Perf minor 2 (--all limit wiring untested).** Added
  `TestListAllDefaultsToMaxPageSize` pinning --all→limit=1000, explicit
  --limit preservation, and no forced 1000 without --all.
- **Coherence minor 2 (case-evidence completeness unenforced).** Wired
  `conformance.ValidateRawCaseEvents` into `cmd/conformance` and `cmd/clisuite`:
  a leg that otherwise passes must now also show every expected case passing
  exactly once for its backend (no missing/unexpected/duplicate/other-backend
  case evidence), via the rawEvents each adapter already captures.

## Round-3 review dispositions (2026-12-23)

Round-3 tally: 4 PASS / 2 FAIL. Both round-2 majors (VerifyCredential 403/5xx
tri-state, config-load classification) were confirmed resolved. The two FAILing
reviewers found new issues in adjacent code paths, fixed below.

### MAJOR-1 — VerifyCredential residual false-success vectors

The round-2 tri-state closed the enumerated statuses but five vectors still
yielded false "authenticated: true" + credential persisted: 200 with a text/html
body (SPA catch-all), 200 with non-contract JSON, 302→/login 200 HTML and 307→204
(redirects followed), and a 404 envelope whose code was an authn/authz refusal.

Fixed in `api/client/client.go`:

- **Redirects disabled.** `New`'s default `http.Client` now sets
  `CheckRedirect: http.ErrUseLastResponse`, so a 3xx is returned to the caller
  instead of being followed. This is general API-client hardening (a redirect to
  an SSO/login front-end must never be treated as proof of authentication), not
  probe-specific; no test relied on redirect-following.
- **2xx requires contract evidence.** `VerifyCredential` returns authenticated
  only for 204 (no body expected) or a 2xx whose response is contract JSON
  (`isContractJSONResponse`: canonical/error media type or a contract-shaped
  body). Any other 2xx is `invalid_response` (fail closed).
- **3xx fail closed.** With redirects disabled, a 3xx is indeterminate →
  classified error, never authenticated.
- **404 rejects authn/authz-refusal codes.** A 404 envelope whose code is
  `authentication_required`/`authentication_failed`/`permission_denied`/
  `insecure_transport` (`authnAuthzFailureCodes`) is a refusal, not proof the
  handler was reached; it returns the classified api error.

Pinned by `TestVerifyCredentialFailsClosed` (18 cases incl. all five vectors)
and the login-level `TestLoginFailsClosedOnNonContractProbeResponses`.

### MAJOR-2 — invalid_response violated the published exit-code mapping

`docs/contract/error-codes-v1.json` models `invalid_response` with `status: 0`
and "maps to exit code 10", but `Error.ExitCode()` switched on HTTP status
before code, so a status-carrying invalid_response exited by status (SPA-404→5,
malformed 400→8, etc.). Fixed by checking `Code == CodeLocalInvalidResponse`
before the status switch in `ExitCode()`, so invalid_response always exits 10
while preserving the HTTP status for debugging. Pinned by
`TestInvalidResponseAlwaysExitsServerError` across statuses
0/200/400/401/403/404/409/412/413/415/429/500/503 and the decodeErrorEnvelope
path.

### Minors

- **Tests minor 1 (case-evidence wiring had no teeth).** Extracted the
  enforcement into `evaluateLegWithCaseEvidence` in both `cmd/conformance` and
  `cmd/clisuite` (process-level `evaluateLeg` + `ValidateRawCaseEvents` in one
  function) and added command-level tests
  (`TestEvaluateLegWithCaseEvidenceRejectsIncompleteCaseEvidence` etc.) plus
  comprehensive `ValidateRawCaseEvents` unit tests in
  `conformance/suite_test.go` (missing/duplicate/unexpected/other-backend/
  fail/skip/malformed inputs). Mutation-proven: neutering the
  `ValidateRawCaseEvents` call flips the command-level test red in both
  packages; revert restores green.
- **Tests minor 2 (benchmark/runner flake, pre-existing).** Fixed the ordering
  assumption in `TestRawCoverageRejectsTamperingAndMissingFields/
  repeated_write_ordinal`: the raw stream is in completion order (nondeterministic
  under load), so hardcoding `writeOrdinal=0` was a no-op whenever `objects[1]`
  already held ordinal 0. The mutation now copies `objects[0]`'s ordinal identity
  fields onto `objects[1]`, forcing a duplicate regardless of order. 30/30 + 15/15
  repeated runs green.
- **Tests minor 3 (internal/idempotency TestDoWaitTimeout_API008 deadlock,
  pre-existing).** Root cause: `waitForCall` increments the service waiter count
  before the wait-timer goroutine arms against the manual clock, and
  `ManualClock.Sleep` computes its deadline from the clock value at registration.
  Under CPU starvation the test could observe `WaiterCount()==1`, advance the
  clock, and only then have the timer arm against the already-advanced clock —
  never firing and deadlocking `<-waiterDone`. Test-only fix: wait for
  `fixture.clock.SleeperCount() >= 1` (timer provably armed against the
  pre-advance time) before advancing the clock. No change to the critical service
  concurrency. 20/20 repeated runs green.
- **Tests minor 4 (tokenStore not classified at source).** `tokenStore`
  load/save/erase now classify their own failures (`CodeLocalInternalError`;
  `save`'s `ValidateProfileName` → usage error) at the source, matching
  `configStore`; callers return the pre-classified error as-is.
- **Quality minor 2 (stale comment).** Fixed the `client_test.go` comment that
  described pre-fix VerifyCredential behavior.
- **Quality minor 3 (retryable derivation unpinned).** Added
  `TestNewLocalErrorRetryableMatchesRegistry` pinning `NewLocalError`'s
  retryable hint to the `error-codes-v1.json` registry.
- **Spec minor 1 / Quality minor 1 / Perf minor (2xx body-blind, redirects,
  structural 404).** All three are MAJOR-1 above.
- **Spec informational (no /api-keys HTTP routes in production).** Logged for
  P2-004/P2-014 ownership; the API-key surface is contract-only at this stage
  and outside P2-011's CLI scope.
- **UX minor (fresh-install status dishonest storageBackend).** 
  `resolveCredential`'s environment fallback now returns no credential when
  `I18N_API_KEY` is unset, so a fresh-install `status` no longer claims
  `storageBackend:"environment"` with no backing variable.
- **UX minor (a) (403/5xx login messages lacked "nothing was stored").** Added
  `(*client.Error).WithMessage` (preserves status/code/requestId/retryable/cause)
  and used it in `login` to append "; nothing was stored" to every
  non-authenticating probe failure, consistent with the 401 path. Pinned in
  `TestLoginFailsClosedOnNonAuthenticatingProbeResponses`.
- **UX minor (b) (config-corruption messages lacked path/remedy).**
  `configStore.load` failure messages now name the config file path and offer a
  remedy ("fix it or remove it to start fresh").
- **UX minor (c) (401 login discards server requestId) — documented trade-off,
  no code change.** `VerifyCredential` returns a clean `(false, nil)` boolean for
  a definitive 401 rejection, which intentionally discards the 401 envelope's
  requestId. Preserving it would require returning `(false, err)`, collapsing the
  meaningful bool (definitive-rejection vs indeterminate) that ADR-0021 §5.3
  relies on. The requestId of a *refused* credential has limited correlation
  value (no server-side session is created). Decision: keep the clean tri-state;
  revisit if rejection-correlation becomes a requirement.
- **Coherence minor 1 / Perf minor (decodeErrorEnvelope didn't validate required
  fields).** `decodeErrorEnvelope` now requires non-empty `code` and `message`
  (else `invalid_response`), so a contract-shaped-but-empty 404 envelope is not
  accepted as proof of authentication.
- **Coherence minor 2 (status:0 semantics in fail-closed envelopes).** Cosmetic;
  documented. A fail-closed local error carries `status: 0` even when a response
  was received, because the status could not be trusted/parsed; the HTTP status
  is preserved on the relayed error where it is meaningful.

### Known issues (deferred, pre-existing, out of P2-011 scope)

- None remaining from round 3. The two pre-existing flaky tests (benchmark/runner
  repeated_write_ordinal, internal/idempotency TestDoWaitTimeout_API008) were
  fixed this round as described above.

## Round-4 review dispositions (2026-12-23)

Round-4 tally: 3 PASS / 3 FAIL. Both round-3 majors (VerifyCredential hardening,
invalid_response exit code) were confirmed resolved in production code by all six
reviewers. The three FAILs converged on two issues, fixed below.

### ISSUE-1 — 404 deny-list incomplete; replaced with an allow-list (ux + quality)

The round-3 `authnAuthzFailureCodes` deny-list covered only 4 of the 6 registry
authn/authz refusal codes; a 404 carrying `token_expired` or `scope_exceeded`
still reported "authenticated" and stored the credential (confirmed empirically
by two reviewers against a real binary). A deny-list can never be complete, so
the 404 branch now uses an **allow-list**: only `code == resource_not_found`
(the registry's sole 404 code) proves authentication; any other code at 404 —
refusal or ambiguous — fails closed. This is complete by construction and
behavior-identical against the real server. The `authnAuthzFailureCodes` map was
removed.

`isContractJSONResponse` was also hardened (round-4 ISSUE-1 + minor):
- the media type is compared with `mime.ParseMediaType`, so the match is
  boundary-exact — `application/json; charset=utf-8` matches but
  `application/jsonp` does not;
- `schemaVersion` must be exactly the number `1` (not merely present);
- `kind` must be a non-empty string and must not be `"error"` — a 200 carrying
  an error envelope is a misbehaving intermediary, not affirmative evidence.

Pinned by `TestVerifyCredentialFailsClosed` (all six refusal codes at 404;
200 full error envelope; 200 minimal kind=error doc; application/jsonp boundary;
a charset-parameter positive control) and the CLI-level
`TestLoginFailsClosedOnNonContractProbeResponses` (token_expired, scope_exceeded,
200 error envelope — asserting non-zero exit and nothing stored).

### ISSUE-2 — redirect vectors were loops, not chains; CheckRedirect revert was undetected (tests)

The only handlers setting `Location` answered the SAME 3xx for every path — a
redirect loop. Go's default client abandons a loop after 10 hops with an error,
so those cases failed closed even with `CheckRedirect` reverted and could not
detect the revert. Added `TestVerifyCredentialRedirectChainsFailClosed`
(api/client) and `TestLoginRedirectChainsFailClosed` (cmd/i18nctl): mux-based
mocks whose redirect TARGET would read as "authenticated" if followed
(307→204 via the 204 branch; 302→200 contract JSON via the 2xx contract branch;
302→200 HTML). **Mutation-proven**: reverting the CheckRedirect enforcement
makes the client follow the chain and report `authenticated=true` (client level)
and store the credential (CLI level); both tests catch it, and revert restores
green.

### Minors

- **Dead code (errors.go).** Removed the unreachable `case CodeLocalInvalidResponse`
  in `ExitCode`'s `Status==0` switch — the code-first check above it already
  returns exit 10 for every invalid_response.
- **Stale comment (client.go).** The `verifyProbePath` doc no longer says
  "any other HTTP status"; it now describes the affirmative-contract-evidence
  rule.
- **Non-hermetic test.** `testDeps` now clears `I18N_API_KEY` and `I18N_SERVER`
  so command-level tests are isolated from the ambient environment (previously
  `TestStatusAuthenticatedAndLoggedOut` failed when `I18N_API_KEY` was exported).
  Verified green with both variables set ambiently. Tests that need them call
  `t.Setenv` explicitly after `testDeps`.
- **Dedicated I18N_API_KEY-unset test.** Added
  `TestResolveCredentialEnvUnsetReturnsNoCredential` pinning the round-3 fix:
  no stored credential + unset variable → no credential and no backend.
- **CLI-level invalid_response→10 pin.** Added
  `TestGetValueStatusCarryingInvalidResponseExits10`: a status-carrying
  invalid_response (malformed body at 400/401/404/409/429) exits 10, not the
  status-mapped code (8/3/5/6/9).
- **Media-type boundary check.** Folded into the `isContractJSONResponse`
  hardening above (`mime.ParseMediaType`).
- **builtin shadowing.** `WithMessage` no longer shadows the builtin `copy`
  (renamed to `clone`).
- **WithHTTPClient bypasses CheckRedirect.** Redirect-rejection is now enforced
  on the EFFECTIVE client in `New` after options are applied — forced on a
  shallow copy so a caller-supplied `*http.Client` (e.g. the conformance capture
  transport) can no longer silently follow redirects, without mutating the
  caller's instance. `WithHTTPClient`'s doc records the constraint. The
  conformance suites (which use `WithHTTPClient`) remain green.

## Round-5 review dispositions (2026-12-23) — FINAL round

Round-5 tally: 1 PASS / 5 FAIL. Five reviewers independently confirmed the S5
kind-validation gap; two mutation-tested the kind allow-list fix and confirmed
it safe and non-breaking. This is the final fix round: subsequent new
VerifyCredential edge cases that require an increasingly sophisticated
malicious intermediary (a contract-speaking proxy mimicking envelope shape) are
accepted as documented residual threat model (see below), not blocking findings.

### FIX-1 — Kind allow-list in isContractJSONResponse (5 reviewers)

Replaced the kind deny-list (non-empty && != "error") with a closed allow-list
(`contractDocumentKinds`) of known contract document kinds derived from the
published schemas and production handlers: translation-key, translation-value,
translation-cell-page, language-catalog, mutation-result, idempotent-replay,
application, environment, namespace, language, api-key-secret, copy-preview,
diff-preview, exact-replace-preview, translation-job, and the CLI-local kinds
(cli-token-status/-logout/-logout-pending/-reauthentication, cli-profile-list/
-current/-removed, cli-mutation-replay). Arbitrary / case / whitespace variants
("hello", "Error", "error ", "x") now fail closed. Pinned at both client
(`TestVerifyCredentialFailsClosed`) and CLI
(`TestLoginFailsClosedOnNonContractProbeResponses`) level.

### FIX-2 — Hermeticity: clear I18N_OUTPUT and I18N_PROFILE (tests)

`testDeps` now clears all four ambient selectors (I18N_API_KEY, I18N_SERVER,
I18N_OUTPUT, I18N_PROFILE); ambient I18N_OUTPUT=ndjson or I18N_PROFILE=work each
independently broke the cmd/i18nctl suite.

### FIX-3 — WithHTTPClient redirect-enforcement test pin (coherence + tests)

Added `TestVerifyCredentialWithHTTPClientStillRejectsRedirects`: a bare
`WithHTTPClient(&http.Client{})` (nil CheckRedirect) against a 307→204 and a
302→200-contract-JSON chain must fail closed. **Mutation-proven**: moving the
CheckRedirect enforcement before the options loop makes the test fail
(authenticated=true via the WithHTTPClient bypass); revert restores green.

### FIX-4 — 404 branch Content-Type check (perf + tests)

The 404 branch now requires the contract error media type
(`application/vnd.i18n.error+json`) before trusting the envelope, matching the
2xx branch's media-type discipline. Verified safe against the real server: the
production stack renders every error (including the unknown-application 404)
with that media type, and the new FIX-7 conformance case authenticates a valid
credential through the 404 path on both backends. Updated the two mock helpers
that previously omitted the media type (`loginVerificationServer`, the older
`TestVerifyCredential` 404 case) to set it, as the real server does.

### FIX-5 — Vendor media-type exact set (perf)

Replaced the `strings.HasPrefix(mediaType, "application/vnd.i18n.")` prefix
match (which also matched application/vnd.i18n.jsonp and
application/vnd.i18n.unknown+json) with an exact set
(`affirmative2xxMediaTypes`: application/vnd.i18n.canonical+json,
application/json) compared after `mime.ParseMediaType`. Pinned with
application/vnd.i18n.jsonp and application/vnd.i18n.unknown+json boundary cases.

### FIX-6 — Stale comments (quality + tests)

Updated the deny-list-era comments in `client_test.go` (TestVerifyCredential
header, the round-2 residual header) and `auth.go` (login verify comment) to
reflect the allow-list + exact-media-type + kind-allow-list semantics.

### FIX-7 — Conformance-level VerifyCredential case (coherence)

Added the `verify_credential` case to the cli_auth suite: it runs
VerifyCredential through the production handler stack on both backends — a
valid API key is reported authenticated (probe reaches the handler, which
answers a uniform 404 resource_not_found for the nonexistent probe application),
and an unknown key is definitively rejected (clean 401). Passes on sqlite and
postgres.

## VerifyCredential Threat Model

1. **Best-effort, probe-based verification.** `VerifyCredential` sends one
   lightweight probe request to a deliberately nonexistent application path and
   classifies the response. It is a pre-store sanity check, not a definitive
   authentication proof.
2. **Threat model.** The verification is sound against a correctly deployed
   i18n server OR an honest intermediary that does not mimic contract envelope
   shape. The layered checks (redirect-rejection, exact media type, kind
   allow-list, schemaVersion==1, 404 resource_not_found allow-list) defeat
   casual misconfiguration: SPA catch-alls, SSO/login fronting proxies, and
   junk-JSON intermediaries all fail closed.
3. **Residual risk (accepted).** A malicious, contract-speaking intermediary
   that deliberately mimics the envelope shape (correct media type, a
   allow-listed kind, schemaVersion 1, and a resource_not_found 404) can defeat
   probe-based verification and cause a credential to be stored. This is
   accepted as residual threat model for the final round — raising the bar
   further requires a dedicated introspection endpoint, not more probe
   heuristics.
4. **Mitigation.** An invalid credential fails on first real command use: the
   server answers 401 and the CLI exits 3 (unauthenticated). So even in the
   residual case, a wrong/revoked key surfaces immediately on the first real
   operation rather than silently persisting.
5. **Future.** A dedicated `GET /v1/auth/verify` introspection endpoint (P2-001
   scope) would provide definitive credential verification and retire the
   probe-based approach.

## Round-6 review dispositions (2026-12-23) — final one-case cleanup

Round-6 tally: 5 PASS / 1 FAIL. All round-5 fixes confirmed resolved; all 12
critical scenarios pass. The single remaining issue (all six reviewers): FIX-4
(the 404 error-media-type check) lacked a mutation-pinning test.

- **FIX-4 mutation pin (tests).** Added two cases to
  `TestVerifyCredentialFailsClosed` (api/client) and
  `TestLoginFailsClosedOnNonContractProbeResponses` (cmd/i18nctl): a 404
  carrying a VALID `resource_not_found` envelope but a wrong (`text/html`) or
  missing Content-Type must fail closed. **Mutation-proven**: deleting the 404
  error-media-type check makes both cases fail at both levels (the valid
  envelope is then accepted and reads as authenticated); restore returns green.
- **Comment (spec + tests).** Updated the `VerifyCredential` doc comment, which
  still said "canonical JSON media type … a non-error kind", to reflect the
  exact media-type set, the kind allow-list, and the 404 error-media-type
  requirement (round-5 FIX-1/FIX-4/FIX-5).

