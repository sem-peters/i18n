# ADR 0010: OpenAPI `/v1` paths and structured error registry

- **Status:** Decided for the contract skeleton under **ADR 0019 as controlling handoff**. ADR 0017 is non-normative background; endpoint implementation and generated-client tests are pending.
- **Date:** 2026-12-21
- **Requirements:** API-001, API-005, API-006, API-008, AUTH-003, CLT-005, SEC-001, SEC-003, DFF-004, DFF-007; specification section 14 item 4

## Context

Clients need stable route and operation names before handlers exist. Errors also need machine-readable codes without leaking scopes, secrets, or translation content.

## Decision

The normative skeleton is `api/openapi/v1/openapi.json` (OpenAPI 3.1.0). Its root has `x-implementation-status: "contract-only"`; a path's presence is not a claim that a handler exists.

### Route conventions

1. All public REST routes begin `/v1`. Path parameters are lowerCamelCase: `{applicationSlug}`, `{environmentSlug}`, `{namespaceSlug}`, `{locale}`, `{translationKey}`, `{jobId}`, and `{keyId}`.
2. Resources are plural nouns. Non-CRUD actions use a colon suffix, such as `:preview`, `:apply`, `:cancel`, and `:rotate`; `imports:upsert` names the canonical upsert action.
3. `operationId` is unique lowerCamelCase and is the exact `operation` component of API-008 scope. Renaming an operationId is a contract change requiring an ADR.
4. Query names are lowerCamelCase. Singleton parameters may not repeat. Cursor pagination uses `limit`, `cursor`, and deterministic `order`; filter semantics remain those in DOM-012. The sole CLT-005 wire exception is the RFC 8628 `user_code` query on `GET /v1/auth/oidc/device-codes:verify`, required so `verification_uri_complete` remains standard; its canonical approval body uses `userCode`.
5. Every public resource mutation has a required `Idempotency-Key` header except login, OIDC, and offline bootstrap flows. `localLogout` is deferred until P2-001 and is not exempt when exposed. Reads do not require the header. Copy and exact-replace apply additionally require `X-I18N-Receipt`, included in the API-008 canonical request envelope as `receipt`. **HELD:** any deletion-confirmation header or `confirmation` envelope property is not approved and requires separate revision-domain and phase/DEP approval. The former boolean `confirm=true` query parameter is removed from all five existing resource-delete operations; their routes, operationIds, and API-008 requirements are preserved, but no populated public deletion may claim an approved confirmation algorithm until the separate P7-006 public-contract decision. P1-010 remains an internal-only primitive/token design input and activates no public route.
6. Canonical imports accept only the versioned canonical JSON/NDJSON media types. Exports use content negotiation and return revision/ETag headers. Convenience locale JSON is export-only. **ADR 0019 controls** the strong exact-byte ETag algorithm v1 and actual-body reorder behavior; ADR 0009 is cited only for still-active canonical schema/versioning rules. Projected ETag v2 is withdrawn, and any incarnation/export-incarnation binding is HELD rather than active.
7. Application creation uses instance idempotency scope. Routes under `/v1/applications/{applicationSlug}` use that application's scope. No cross-application diff/copy route exists.
8. **Deletion replacement and public confirmation are HELD.** ADR 0019 controls; ADR 0017 is non-normative background. Generic `prepareDeletion`/`applyDeletion` replacement routes and ADR 0017 incarnation bindings are not approved pending a complete revision-domain key table and plan phase/DEP placement. Existing resource routes, including the **P2-007 environment-local translation deletes** (`deleteTranslationKey`/`deleteTranslationValue`, ratified from the contract-only placeholder `deleteTranslation` by P2-009/ADR-0036; **ratified by coordinator decision in the P2-009 round-1 review**), are preserved with their existing operationIds and API-008 behavior. Boolean `confirm=true` is removed and is not endorsed, accepted, or presented as approved; no `c1_` token, confirmation envelope, incarnation/ABA binding, or held error code is introduced. Any future public confirmation contract is deferred to **P7-006** for separate revision-domain and phase/DEP approval, with **P1-010 internal-only** primitive/token design kept separate and no public activation implied. Cookie-authenticated mutations require `X-I18N-CSRF`; `localLogout` carries `x-deferred-until: "P2-001"` and the narrow post-self-revocation replay rule in ADR 0018.

9. **CLT-005 device/token contract:** ADR-0021 adds seven operationIds and explicit OAuth wire schemas. Device creation, verification/approval, and polling are OIDC-exempt; first-party CLI refresh/revocation are exempt only as part of the login/OIDC token lifecycle; status/JWKS are reads. Token polling, refresh, and revocation have no `Idempotency-Key` parameter, and a supplied key is rejected as not applicable rather than silently ignored. No exempt flow emits API-008 replay headers or returns secrets from replay. Every new server route and `getJwks` is contract-only until **P2-001**; the CLI variant of `localLogin` is also P2-001-deferred while its SPA variant remains P1-003. P1-004's CLI-server-route prohibition and P2-011's CLI-only boundary are unchanged. Plan-owner ratification of the P2-001 ownership/DEP/REQ text remains required before implementation; no plan file is edited by this contract increment.

### Skeleton operation registry

| Method and path | operationId | Mutation scope |
|---|---|---|
| `POST /v1/auth/login` | `localLogin` | Exempt login; SPA variant P1-003, CLI token variant contract-only until P2-001 |
| `POST /v1/auth/logout` | `localLogout` | Instance; **deferred until P2-001** |
| `POST /v1/auth/oidc/start` | `oidcStart` | Exempt OIDC |
| `GET /v1/auth/oidc/callback` | `oidcCallback` | Exempt OIDC/read |
| `GET /v1/auth/csrf` | `getCsrfToken` | Authenticated session read; `X-I18N-CSRF` required for cookie mutations |
| `GET /v1/auth/jwks` | `getJwks` | Public read; public keys only; contract-only until P2-001, not an unowned Phase 1 route |
| `POST /v1/auth/oidc/device-codes` | `createDeviceCode` | Exempt OIDC device authorization; no Idempotency-Key; contract-only until P2-001 |
| `GET /v1/auth/oidc/device-codes:verify` | `getDeviceVerification` | SPA-session read; OIDC/read-exempt; contract-only until P2-001 |
| `POST /v1/auth/oidc/device-codes:verify` | `approveDeviceCode` | SPA session + CSRF; exempt OIDC approval; no Idempotency-Key; contract-only until P2-001 |
| `POST /v1/auth/oidc/token:poll` | `pollDeviceToken` | Exempt OIDC polling; no Idempotency-Key or secret replay; contract-only until P2-001 |
| `POST /v1/auth/oidc/token:refresh` | `refreshCliToken` | Exempt first-party login/OIDC token lifecycle; no Idempotency-Key; rotation/reuse family revocation; contract-only until P2-001 |
| `POST /v1/auth/oidc/token:revoke` | `revokeCliToken` | Exempt first-party login/OIDC token lifecycle; no Idempotency-Key; CLI logout uses this route, not localLogout; contract-only until P2-001 |
| `GET /v1/auth/cli/status` | `getCliTokenStatus` | CLI access-token authenticated read; no Idempotency-Key or secrets; contract-only until P2-001 |
| `GET /v1/language-catalog` | `getLanguageCatalog` | Read |
| `GET /v1/applications` | `listApplications` | Read |
| `POST /v1/applications` | `createApplication` | Instance |
| `GET/PATCH/DELETE /v1/applications/{applicationSlug}` | `getApplication` / `updateApplication` / `deleteApplication` | Application; existing route retained, replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `GET/POST /v1/applications/{applicationSlug}/languages` | `listLanguages` / `addLanguage` | Application |
| `PATCH/DELETE /v1/applications/{applicationSlug}/languages/{locale}` | `updateLanguage` / `removeLanguage` | Application; existing route retained, replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `PUT /v1/applications/{applicationSlug}/language-order` | `reorderLanguages` | Application |
| `PUT /v1/applications/{applicationSlug}/source-locale` | `setSourceLocale` | Application |
| `GET/POST /v1/applications/{applicationSlug}/namespaces` | `listNamespaces` / `createNamespace` | Application |
| `GET/PATCH/DELETE /v1/applications/{applicationSlug}/namespaces/{namespaceSlug}` | `getNamespace` / `updateNamespace` / `deleteNamespace` | Application; existing route retained, replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `GET/POST /v1/applications/{applicationSlug}/environments` | `listEnvironments` / `createEnvironment` | Application |
| `GET/PATCH/DELETE /v1/applications/{applicationSlug}/environments/{environmentSlug}` | `getEnvironment` / `updateEnvironment` / `deleteEnvironment` | Application; existing route retained, replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `PUT /v1/applications/{applicationSlug}/environment-order` | `reorderEnvironments` | Application |
| `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys` | `listTranslationCells` | Read; ratified by P2-009/ADR-0036 from the contract-only placeholder `listTranslations` (**ratified by coordinator decision in the P2-009 round-1 review**) |
| `GET/PUT/DELETE /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys/{translationKey}` | `getTranslationKey` / `putTranslationKey` / `deleteTranslationKey` | Application; ratified by P2-009/ADR-0036 from the contract-only placeholders `getTranslation`/`putTranslation`/`deleteTranslation` (**ratified by coordinator decision in the P2-009 round-1 review**); existing P2-007 environment-local delete preserved; replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `GET/PUT/DELETE /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/keys/{translationKey}/values/{locale}` | `getTranslationValue` / `putTranslationValue` / `deleteTranslationValue` | Application; published by P2-009/ADR-0036 (**ratified by coordinator decision in the P2-009 round-1 review**); existing P2-007 environment-local delete preserved; replacement HELD; delete boolean confirmation removed and public confirmation HELD for P7-006 |
| `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/export` | `exportEnvironment` | Read |
| `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/export` | `exportNamespace` | Read |
| `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/locales/{locale}/export` | `exportEnvironmentLocale` | Read; ratified by P3-004/ADR-0047 |
| `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/locales/{locale}/export` | `exportNamespaceLocale` | Read; ratified by P3-004/ADR-0047 |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/imports:upsert` | `bulkUpsert` | Application |
| `POST /v1/applications/{applicationSlug}/diffs:preview` | `previewDiff` | Application |
| `GET /v1/applications/{applicationSlug}/diffs/summary` | `diffSummary` | Read; published by P4-008/ADR-0057 |
| `GET /v1/applications/{applicationSlug}/diffs/values` | `diffValues` | Read; published by P4-008/ADR-0057 |
| `GET /v1/applications/{applicationSlug}/diffs/keys` | `diffKeys` | Read; published by P4-008/ADR-0057 |
| `GET /v1/applications/{applicationSlug}/diffs/export` | `diffExport` | Read; published by P4-008/ADR-0057; carries the P3-001 revision/ETag headers |
| `GET /v1/applications/{applicationSlug}/diffs:preview/values` | `previewDiffValues` | Read; receipt-bound (`X-I18N-Receipt`); published by P4-003/ADR-0053 |
| `GET /v1/applications/{applicationSlug}/diffs:preview/keys` | `previewDiffKeys` | Read; receipt-bound (`X-I18N-Receipt`); published by P4-003/ADR-0053 |
| `GET /v1/applications/{applicationSlug}/diffs:preview/export` | `previewDiffExport` | Read; receipt-bound (`X-I18N-Receipt`); published by P4-003/ADR-0053; carries the P3-001 revision/ETag headers |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:preview` | `previewPreviousCopy` | Application |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/copy-previous:apply` | `applyPreviousCopy` | Application |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:preview` | `previewExactReplace` | Application |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/exact-replace:apply` | `applyExactReplace` | Application |
| `POST /v1/applications/{applicationSlug}/environments/{environmentSlug}/translation-jobs` | `startTranslationJob` | Application |
| `GET /v1/applications/{applicationSlug}/translation-jobs/{jobId}` | `getTranslationJob` | Read |
| `POST /v1/applications/{applicationSlug}/translation-jobs/{jobId}:cancel` | `cancelTranslationJob` | Application |
| `GET/POST /v1/applications/{applicationSlug}/api-keys` | `listApiKeys` / `createApiKey` | Application |
| `GET/PATCH/DELETE /v1/applications/{applicationSlug}/api-keys/{keyId}` | `getApiKey` / `updateApiKey` / `revokeApiKey` | Application |
| `POST /v1/applications/{applicationSlug}/api-keys/{keyId}:rotate` | `rotateApiKey` | Application |
| `POST /v1/applications/{applicationSlug}/translation-cache:purge` | `purgeTranslationCache` | Application |
| `GET /v1/applications/{applicationSlug}/audit-events` | `listApplicationAuditEvents` | Read |
| `GET /v1/audit-events` | `listInstanceAuditEvents` | Instance read |

The active registry contains **72 unique operationIds** (exact count verified against `api/openapi/v1/openapi.json` in this contract-repair round): the original skeleton plus `createDeviceCode`, `getDeviceVerification`, `approveDeviceCode`, `pollDeviceToken`, `refreshCliToken`, `revokeCliToken`, and `getCliTokenStatus`, plus the P2-009/ADR-0036 translation-surface reconciliation (the contract-only placeholders `listTranslations`/`getTranslation`/`putTranslation`/`deleteTranslation` replaced by the seven implemented operations `listTranslationCells`, `getTranslationKey`, `putTranslationKey`, `deleteTranslationKey`, `getTranslationValue`, `putTranslationValue`, `deleteTranslationValue`; **ratified by coordinator decision in the P2-009 round-1 review**), plus the P4-003/P4-006/P4-007/P4-008 contract publications recorded in the ratification note below. `localLogin` remains one operation with two closed variants. The OpenAPI root `x-cli-device-token-contract` carries the same ownership, deployment-mode, and API-008 mappings. Exempt token flows create no API-008 record and emit no replay headers; device atomic state transitions, refresh rotation/reuse family revocation, and domain-idempotent revocation supply their safe retry behavior. Existing `localLogout` deferral and narrow `self_logout` replay are unchanged.

**Ratification note — P4 operation-registry catch-up (coordinator decision, this contract-repair round).** The registry sync is a catch-up repair for the P4-003/P4-006/P4-007/P4-008 contract publications, each already ADR'd in its own task ADR: `previewDiffValues`, `previewDiffKeys`, `previewDiffExport` (P4-003/ADR-0053); `previewPreviousCopy`, `applyPreviousCopy` (P4-006/ADR-0055); `previewExactReplace`, `applyExactReplace` (P4-007/ADR-0056); `diffSummary`, `diffValues`, `diffKeys`, `diffExport` (P4-008/ADR-0057). The P4-006/P4-007 rows were already present in this table; this repair adds the remaining seven rows and documents the Content-Revision/Structure-Revision/Export-Structure-Hash/ETag response headers on `diffExport` and `previewDiffExport` per the P3-001 snapshot-read semantics (revision vector + exact-byte ETag, ADR-0019 algorithm v1). **No operationId is renamed or removed.**

**Ratification note — dead-component removal (coordinator ruling, acting API-contract owner, 2026-12-24).** Per the ADR-0041 round-1 MAJOR-8 disposition (which left this call to the API-contract owner), the unreferenced `components/parameters/LocaleRequired` and `components/responses/ResourceNotModified` definitions are removed from `api/openapi/v1/openapi.json`. Rationale: both were verifiably unreferenced (each appeared exactly once repo-wide — its own definition; zero `$ref`s), and the spectral `--fail-severity=warn` half of `make test-contract` flagged them as `oas3-unused-component` warnings, blocking `make test` since the P2-010 round-1 review recorded the corrected claim (the warnings themselves pre-date P2-010, which changed no contract file). Removal is the minimal repair; no operation, path, schema, or operationId changes, and the components are not wired into any operation. **Known gap (owned by P9-008 documentation):** wiring 304 `ResourceNotModified` responses into the conditional-GET export operations is a future contract enhancement, deliberately not part of this repair.

### Confirmation-hold reconciliation

The former OpenAPI `Confirm` component and its five references were removed rather than renamed or replaced. `deleteApplication`, `removeLanguage`, `deleteNamespace`, `deleteEnvironment`, and the P2-007 translation deletes `deleteTranslationKey`/`deleteTranslationValue` (ratified from the contract-only placeholder `deleteTranslation` by P2-009/ADR-0036; **ratified by coordinator decision in the P2-009 round-1 review**) retain their exact routes, operationIds, `x-adr-status` preservation markers, `Idempotency-Key`, and existing response registry entries. Each carries `x-confirmation-contract.status: "held"`, `deferredUntil: "P7-006"`, `booleanConfirmApproved: false`, and `publicAlgorithmApproved: false`.

This is a hold on the **public confirmation algorithm**, not deletion of the existing resource routes or their operationIds. It does not approve an unconfirmed populated delete. P7-006 owns any future public confirmation contract and must receive a complete revision-domain key table and explicit phase/DEP placement before activation. P1-010 owns only internal impact/confirmation primitives and fixtures; its token design is not a public `c1_` envelope, a generic replacement route, or evidence of public approval. The unrelated existing `purgeTranslationCache` body property `confirmation: "PURGE"` is a cache-purge input, not a deletion confirmation algorithm, and remains covered.

**HELD — not approved operation-registry entries:** generic `prepareDeletion` and `applyDeletion` replacement routes from non-normative ADR 0017. They require a complete revision-domain key table and plan phase/DEP placement before any reissue. Existing resource deletion routes remain in the registry; the P2-007 environment-local translation deletes `deleteTranslationKey`/`deleteTranslationValue` are explicitly preserved (ratified from the contract-only placeholder `deleteTranslation` by P2-009/ADR-0036; **ratified by coordinator decision in the P2-009 round-1 review**).

Member, role, recovery, and additional administration routes must follow this registry pattern when their phases expose them; this skeleton does not claim those handlers are complete. During the API-contract handoff, the OpenAPI document and this registry must be updated together; a temporary operationId mismatch is a handoff blocker, not permission to implement a held replacement route.

### Error envelope

Errors use `application/vnd.i18n.error+json; schema=1` and `docs/contract/schemas/error-v1.schema.json`:

```json
{
  "schemaVersion": 1,
  "kind": "error",
  "error": {
    "status": 409,
    "code": "idempotency_payload_mismatch",
    "message": "The idempotency key was already used with a different payload.",
    "requestId": "01ARZ3NDEKTSV4RRFFQ69G5FAV",
    "retryable": false,
    "details": []
  }
}
```

`status` must equal the HTTP status. `requestId` is a server ULID independent of the client's idempotency key. `details` contains at most 100 field/reason/message entries and never contains request bodies, credential material, or translation values. `retryAfterSeconds` is optional and is required for 429 and temporary 503 responses; the HTTP `Retry-After` header carries the same delay. `retryable` means the identical request may succeed later without semantic changes; it is false for mismatch, expiry, stale receipts/revisions, and permission failures.

The normative code/status/retryable registry is `docs/contract/error-codes-v1.json`. Important mappings include:

- **400:** `invalid_json`, `invalid_canonical_json`, `invalid_ndjson`, `schema_version_unsupported`, `unknown_field`, `duplicate_key`, `validation_failed`, `desired_state_incomplete`, `invalid_idempotency_key`, `idempotency_clock_skew`, `invalid_receipt`, `locale_use_catalog_entry`, `language_not_in_catalog`, `language_mapping_immutable`.
- **401:** `authentication_required`, `authentication_failed`, `token_expired`.
- **403:** `permission_denied`, `scope_exceeded`, `insecure_transport`.
- **404:** `resource_not_found` (also permitted for unauthorized single-resource anti-enumeration).
- **409:** `idempotency_payload_mismatch`, `revision_conflict`, `receipt_stale`, `receipt_expired`, `receipt_hash_mismatch`, `resource_conflict`, `job_cancellation_conflict`, `catalog_version_conflict`.
- **410:** `idempotency_key_expired`, `job_result_expired`. Receipt expiry is deliberately 409, not 410.
- **412:** `precondition_failed` for HTTP ETag preconditions; domain revision conflicts remain 409.
- **413:** `payload_too_large`, `value_too_large`, `bulk_limit_exceeded`.
- **415:** `unsupported_media_type`.
- **429:** `rate_limited`, `provider_rate_limited`.
- **500:** `internal_error`.
- **503:** `overloaded`, `idempotency_wait_timeout`, `idempotency_recovery_required`, `database_unavailable`, `provider_unavailable`.
- **504:** `deadline_exceeded`.

**HELD reserved codes, not active approval:** `invalid_confirmation`, `confirmation_expired`, `confirmation_stale`, `confirmation_mismatch`, and `resource_incarnation_conflict`. These belong to held generic deletion/incarnation designs and require an ADR 0019-approved revision-domain key table and plan phase/DEP placement before use. No resource-delete operation in this OpenAPI document references or emits them. Any legacy row in `docs/contract/error-codes-v1.json` is not activation evidence; its registry owner must mark it held or remove it in a coordinated registry change rather than treating it as approval. Existing P2-007 environment-local delete is preserved.

Unknown future codes must be handled conservatively by clients. New codes are added to the registry and golden error tests; changing the meaning of an existing code requires a new contract version.

## Consequences

- OperationIds become persistent compatibility identifiers, not disposable handler names.
- Clients can distinguish retry, fresh-review, reauthentication, and operator-action paths without parsing messages.
- Full OpenAPI semantic lint and generated-client tests remain required in addition to the standalone structural checker.

## Verification required later

Lint every path, parameter, reference, media type, response, and mutation header; verify unique operationIds and registry agreement; generate both clients; and exercise every error family plus secret-leak scans. Contract-only skeleton checks do not prove route implementation or authorization.
