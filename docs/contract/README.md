# Public API Contract Artifacts

**Status:** Contract-only remediation increment. These files do not claim that handlers, production codecs, generated clients, database adapters, or acceptance suites exist. Exact-replace **apply remains unimplemented until Phase 4**. No requirement is marked complete here. Read [`P0-contract-remediation-verification.md`](P0-contract-remediation-verification.md) and [`fixtures/BLOCKED.md`](fixtures/BLOCKED.md) before using any fixture as evidence; ADR-0019 controls and ADR-0017 is non-normative background. ETag v2 is withdrawn; projected incarnation/ABA validators, replacement deletion routes, and logout self-revocation replay are explicitly held.

## Primary entry points

- OpenAPI 3.1 skeleton: [`api/openapi/v1/openapi.json`](../../api/openapi/v1/openapi.json)
- Spectral OAS ruleset: [`api/openapi/v1/spectral.yaml`](../../api/openapi/v1/spectral.yaml)
- Governing decisions: [`docs/adr/README.md`](../adr/README.md). **ADR-0019 controls** recovery, retention, exact-byte ETag v1, and this handoff; ADR-0018 controls identity/result mappings. ADR-0017 is non-normative background only and supplies no active ETag-v2, generic-deletion, or incarnation rule. See also `recovery-v1.json` and `fixtures/BLOCKED.md`.
- Defaults: [`defaults-v1.json`](defaults-v1.json)
- Error registry: [`error-codes-v1.json`](error-codes-v1.json)
- Language catalog: [`language-catalog-v1.json`](language-catalog-v1.json)
- Benchmark profile: [`benchmark-profile-v1.json`](benchmark-profile-v1.json)
- JSON Schemas: [`schemas/`](schemas/)
- Golden fixtures and executable models: [`fixtures/`](fixtures/) and [`tests/validate-contract.pl`](tests/validate-contract.pl)

## Canonical representation quick reference

Canonical media types are:

```text
application/vnd.i18n.canonical+json; schema=1
application/vnd.i18n.canonical+ndjson; schema=1
application/vnd.i18n.error+json; schema=1
```

- Property names are lowerCamelCase ASCII. Every document/record has `schemaVersion: 1` and a `kind`.
- `null` in `values` means missing. Any string, including `""`, is present exact content. Omitted upsert items/locales remain unchanged; omitted exact-replace keys delete; omitted exact-replace namespaces/locales are errors.
- A key object/record represents presence even when every value is null. Exact replace does not create or delete namespaces/languages.
- Revisions are unsigned decimal strings, not JSON numbers. Revision vectors contain `contentRevision`, `structureRevision`, and `exportStructureHash`.
- CJSONv1 is RFC 8785 restricted to the contract's ASCII object names and safe-integer profile. Unknown fields, duplicate names, invalid UTF-8, noncanonical numbers, and noncanonical bytes are rejected.
- Canonical JSON fixture files have no trailing LF. NDJSON has one compact record per LF and requires the final LF; CRLF and blank lines are invalid.
- NDJSON idempotency hashes use `uint32-be length || record bytes` per record. Export representation hashes cover actual uncompressed bytes, including NDJSON LF bytes.
- Convenience export uses `locale → namespace → literal key → string` for environment and namespace reads. Namespace identity prevents cross-namespace collisions; dots remain literal (`a` and `a.b` are siblings), nested-object expansion is invalid, missing values are omitted, and empty strings remain present. It is export-only and not round-trip-safe.
- Closed canonical shape changes increment `schemaVersion` and require negotiated migration; see ADR 0009.

### Pinned golden vectors

These values are regression anchors, not randomly recomputed expectations on each test run:

| Vector | Value |
|---|---|
| Export-structure hash | `sha256:43a67d4edce3aefa5e3703e0e82a4624693ecf7126a717a99ac8ae03420ecc7d` |
| Desired-state JSON body hash | `sha256:d32e8a291518fd11c1fae85d056b214c092bbe5344ce5964eb5cc868e9feabb7` |
| Desired-state NDJSON body hash | `sha256:3b465f4eea8888db8005413e614e80f2796ac26e724eacc27d84d94705f8b906` |
| Exact-replace change-set hash | `sha256:17f2393f37b85161e09a6c533aef340d66e6d85a40508129853b441bd6346dda` |
| Ordinary ApplicationCreate parsed-body hash | `sha256:a74288de94c2934dd8f91445de3aaae290546741270473eb9dba0239ec825cca` |
| Ordinary ApplicationCreate envelope hash | `sha256:cf2393c0d2bc9fb5abe23de93595427324181c18900a9ab55648136ac39ff5b1` |
| No-body logout envelope hash (contract vector only) | `sha256:edbb97e43617a3d4a313aab13672622ca67344b7826bf24451a41c2e63b7808e` |
| Snapshot representation and v1 ETag pins | **HELD — incoherent, not acceptance evidence.** See `fixtures/revisions/revision-cases-v1.json` and `fixtures/BLOCKED.md`; no v2 golden was generated. |

ADR-0019 section 5 controls: strong **exact-byte algorithm v1** hashes actual representation bytes, including embedded `structureRevision` and NDJSON LF bytes. Environment-only reorder leaves `exportStructureHash` unchanged but may change the representation hash/ETag; an old validator receives **200 with the new coherent body**, and the new current validator may receive 304. ADR-0017 ETag v2 is withdrawn/non-normative. Old same-ETag/304 expectations are superseded and not acceptance evidence; the validator constructs actual status/header/body tuples as contract-model evidence only.

## API-008 decision summary

The uniqueness tuple is exactly `(subject, operation, application_scope, idempotency_key)`. Keys are canonical uppercase ULIDs. The canonical envelope binds operation, application scope, decoded route/target, sorted query filters, normalized body media type/schema, body hash, optional `receipt`, and applicable exact `ifMatch`. Ordinary `application/json` mutations strictly parse and schema-validate first, reject duplicates/unknown fields/invalid numbers, then hash CJSONv1 of the parsed value; `contentSchema` and content `schemaVersion` are bound, so whitespace and property order do not change the hash. Canonical JSON/NDJSON retain their distinct byte/framing hashes, and no-body mutations hash the empty string. Goldens cover all four branches. Held deletion-confirmation and incarnation/ABA bindings are not active.

After transport limits, authentication, current scope authorization, ULID/canonical validation, and hashing:

1. At `now >= ULID timestamp + idempotency retention`, return 410 and execute nothing—even if the record was purged or the payload differs.
2. A scoped record with a different hash returns 409.
3. A matching completed record replays its original status and bounded non-secret summary **before receipt/revision/eligibility staleness checks**.
4. A matching running record joins single-flight; it never starts a second execution. Wait timeout and uncertain crash recovery return 503 without automatic reexecution.
5. Only first-time execution performs domain stale checks and writes.

Defaults are 400 days for idempotency metadata/summaries, 30 days for job status/full results, and a fixed 15 minutes for receipt validity. Configuration requires idempotency retention ≥ job-result retention; equality is valid. **No retention maximum is approved**; values beyond the former 3,650-day ceiling, including a valid 4,000-day configuration, are accepted. For jobs, `I = ULID + idempotency retention` and `J = job creation + job-result retention`. Direct `getTranslationJob` returns 410 `job_result_expired` at `now >= J`. Only matching `startTranslationJob`/`cancelTranslationJob` API-008 replay returns original status/job ID/state with `resultExpired: true` at `J <= now < I`; at `now >= I`, 410 `idempotency_key_expired` wins, including when I == J. No provider call occurs in these boundary branches.

First secret-producing responses may show a secret once. Replay schemas contain no secret field and set `summary.secretRedacted: true`. Raw `r1_` preview receipts are also first-response capabilities; replay sets `summary.receiptRedacted: true` and never returns the token. Recorded final domain/technical outcomes may replay on 400/404/409/412/500/503/504 with bounded `failure` metadata and idempotency headers. Fresh mismatch/expiry, pre-record rejection/overload, wait timeout, and uncertain recovery remain structured-error-only.

Canonical JSON/NDJSON, OpenAPI, generated types, and stable CLI machine output use **`resultExpired`**. Specification logic and CLI human/table labels may use `result_expired`; snake case is not an accepted machine alias and both spellings never appear in one response. See `field-mappings-v1.json` and `fixtures/compatibility/result-expired-mapping-v1.json` (ADR 0018). Error codes such as `job_result_expired` remain snake case.

See ADR 0011 and `fixtures/idempotency/` for the boundary models, including default/configured/equal/invalid retention, exact `>=` boundaries, direct-versus-replay job expiry, future skew, own-commit retry, and no-reexecution counters. Perl request evaluations are explicitly **sequential contract models**, not concurrent single-flight, database, or outbox proof; the Go harness owns real concurrency evidence.

## Exact-replace contract summary

Preview and apply use the **same** `desired-state-v1` JSON body or desired-state NDJSON header/key records. Apply adds required `X-I18N-Receipt`; the token is not wrapped in the body and is included in the API-008 hash envelope.

- Every application namespace and locale is explicit; empty namespaces are declared.
- Every key has every locale as string or null. All-null keys remain present; omitted keys delete.
- `desiredPayloadHash` is the canonical body hash. `changeSetHash` covers the versioned canonical change set with exact before/after cells and key-presence changes.
- Exact receipts bind target content/structure/namespace revisions and both hashes, with no source-environment revision.
- Receipt tokens contain 256 random bits as `r1_` plus 43 base64url characters. Only SHA-256 token hashes are stored. Validity is exactly 900 seconds; large staging expires with validity while bounded metadata may remain for 400 days.
- Success commits content and exactly one `environment-replaced` outbox event. Validation, authorization, staleness, hash mismatch, and injected failures roll back content and event. Completed matching retry emits no new event.

See ADR 0016 and `fixtures/exact-replace/` for before/desired/change-set/receipt/after documents and the apply/rollback/retry matrix.

## Executable validation

Run from the repository root:

```bash
docs/contract/tests/run.sh
```

Or directly:

```bash
perl docs/contract/tests/validate-contract.pl
```

Run the separate full OAS lint with Node/npm and the owned ruleset:

```bash
cd api/openapi/v1
npx --cache /tmp/opencode/npm-cache --yes @stoplight/spectral-cli@6.17.1 lint --ruleset spectral.yaml openapi.json
```

The Perl suite uses core modules only (`JSON::PP`, `Digest::SHA`, `Test::More`, and others); it does not require Go, Node, a database, or root build files. It emits TAP and exits nonzero on failure.

Coverage includes:

- JSON Schema subset validation and local/external reference resolution.
- Exact canonical bytes, JSON/NDJSON equivalence, fixed payload/change-set hashes, and missing/empty/all-null semantics. Legacy ETag pins are diagnostic only, not acceptance evidence.
- Exact-replace diff, after-state, rollback, retry, and stale revision/hash **sequential models**; these are not database/outbox proof.
- API-008 subject/operation/application isolation, sequential request/replay models, mismatch, secret redaction, recordable failure replay, own-commit replay, ADR-0019 boot-epoch/reconciliation/outbox state models, retention with no maximum, and direct-versus-replay job boundaries.
- Ordinary-JSON parsed-body hashes for all 19 mutations plus canonical JSON/NDJSON/no-body vectors; copy `schemaVersion`/`kind`; namespace-safe convenience exports and dotted-key/collision goldens.
- ADR-0018 result/environment mappings, catalog/default/benchmark invariants (including 36,000-write arithmetic), OpenAPI references, mutation headers, replay unions, and exact-receipt contracts. The ADR/OpenAPI route-registry mismatch remains an explicit TODO handoff blocker.

### Evidence limits

This is a **standalone structural and executable contract-model suite**, not:

- a complete JSON Schema implementation (Spectral separately supplies OAS lint, but not root CI enforcement);
- a production RFC 8785 codec or generated-client test;
- a running HTTP service, authorization suite, or crash-recovery implementation;
- SQLite/PostgreSQL conformance, performance, backup/restore, or security acceptance evidence.

The custom `*-cases-v1.json` files are declarative model inputs, not public payload schemas. Public canonical fixtures are compact CJSONv1; NDJSON fixtures require final LF. Pretty convenience JSON is export-only and not round-trip-safe.

## Cross-agent integration needs

- Root build agent: invoke `docs/contract/tests/run.sh` from the fast-test target and run `api/openapi/v1/spectral.yaml` plus generated-client checks in CI.
- Root stack agent: preserve root-confirmed pins and adopt the selected/approved YAML, Argon2id, age, OIDC, and JWT imports with real consumers and tidy; selection is not current adoption.
- ADR owner: preserve ADR-0019's active exact-byte ETag v1 rule; publish the revision-domain key table and phase/DEP placement, generic deletion/confirmation replay, and logout self-revocation replay rulings before held artifacts become acceptance evidence. Synchronize ADR-0010's route registry with the eventual OpenAPI handoff.
- Plan-traceability owner: change only P0-003's REQ list from `API-001, API-006, API-007, API-008, DOM-011` to `API-001, API-002, API-006, API-007, API-008, DOM-011, DFF-004, TR-007, OPS-005`; do not check the task.
- Implementation agents: use a reviewed RFC 8785 library plus the CJSONv1 restrictions; do not substitute default language JSON encoders.
- API/storage agents: implement the durable scoped idempotency record and transaction ordering, not just an in-memory middleware cache; also resolve the current driver coupling recorded in ADR 0002.
- Phase 4 agent: exact-replace apply is intentionally still unimplemented by this contract baseline.
