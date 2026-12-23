# API Contract

- `client/` is the public Go client for the `/v1` control plane (P2-011, `api/client`, standard library only). It is the "public client" boundary ADR-0002 describes: `cmd/i18nctl` and `api/client` may not import `internal/` server packages (enforced by `tests/architecture/import_graph_test.go`), so the client implements the ULID codec, error-envelope classification, and request/response types against the published contract in `openapi/v1/openapi.json` and `docs/contract/schemas/` rather than importing server internals. Its wire behavior is pinned by the `conformance` CLI suites against a real mounting of the production handler stack.
- `openapi/v1/openapi.json` is the OpenAPI 3.1 `/v1` **contract-only skeleton**. Paths and operationIds do not imply implementation. The current ADR/OpenAPI route-registry mismatch is an explicit handoff TODO, not acceptance evidence.
- ADR-0019 is the controlling recovery/retention/API handoff. The operation registry and error conventions are in `docs/adr/0010-openapi-paths-and-error-codes.md`, subject to the active registry overlay in the verification report. ADR-0017 is non-normative background only; its ETag v2, generic deletion, and incomplete incarnation rules are not implemented.
- Canonical schemas, goldens, defaults, mappings, and the executable validator are in `docs/contract/`. Read `docs/contract/P0-contract-remediation-verification.md` and `docs/contract/fixtures/BLOCKED.md` for evidence limits.
- Every non-exempt mutation requires `Idempotency-Key`; copy and exact-replace apply also require `X-I18N-Receipt` and do not accept redundant `If-Match`. Copy apply now has a closed external schema with required `schemaVersion: 1` and `kind: "copy-apply"`.
- Ordinary `application/json` mutations use strict parse/schema validation followed by CJSONv1 parsed-body hashing with bound `contentSchema`/`schemaVersion`; canonical JSON, canonical NDJSON, and no-body branches have separate pinned vectors.
- Convenience export is `locale → namespace → literal key → string`; dots remain literal and nested expansion is invalid. ADR-0019's exact-byte ETag v1 is active: reorder may change the ETag and an old validator receives 200/new body. ETag v2 is withdrawn; projected incarnation/ABA validators, replacement deletion routes, and logout self-revocation replay remain held pending the named owner decisions. `localLogout` is deferred until P2-001 and uses `X-I18N-CSRF` when eventually exposed.

Run the standalone structural and contract-model checks from the repository root:

```bash
docs/contract/tests/run.sh
```

Run the full OAS lint with the owned ruleset (Node/npm required):

```bash
cd api/openapi/v1
npx --cache /tmp/opencode/npm-cache --yes @stoplight/spectral-cli@6.17.1 lint --ruleset spectral.yaml openapi.json
```

Generated-client tests, running-service contract tests, root CI integration, and dual-database conformance remain separate work.
