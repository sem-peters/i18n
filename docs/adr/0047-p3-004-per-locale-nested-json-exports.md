# ADR 0047: P3-004 per-locale nested JSON convenience exports

- **Status:** Decided (P3-004 implementing agent, 2026-12-23).
- **Date:** 2026-12-23
- **Requirements:** API-007. Task reference only; no requirement is marked complete — completion remains with P9-009 traceability.
- **Tasks/Evidence:** P3-004. Depends on P3-003 (complete, ADR-0046), P3-002 (complete, ADR-0044), and P3-001 (complete, ADR-0043). Evidence: `make conformance SUITE=locale_json_exports` (11 cases) passing on SQLite and PostgreSQL; `make conformance SUITE=canonical_exports`, `make conformance SUITE=snapshot_reads`, `make conformance SUITE=snapshot_files`, and `make conformance SUITE=canonical_translation_api` still passing; `internal/translations`, `internal/api/translationapi`, and `internal/canonical` unit tests passing.

## Context

API-007 requires two export formats: a *canonical lossless format* (delivered by P3-001/P3-002/P3-003 — canonical JSON and NDJSON preserving namespace, key, locale, missing-versus-empty state, and per-value revisions) and a *per-locale nested JSON convenience format* for runtime integration: *"missing values are omitted and empty strings remain present. Document that convenience exports are not round-trip-safe and that nested objects can be ambiguous for literal dotted keys."*

The canonical formats are deliberately verbose: every key carries every declared locale with explicit `null` (missing) versus `""` (present empty) and per-value revision strings. Runtime loaders (i18next, react-intl) consume a fundamentally different shape — one JSON document per locale with dotted keys expanded into nested objects and no missing-value noise. ADR-0046 section 4 reserved the `locale-json` format name in `canonical.ComputeETag` for exactly this purpose and left the format unimplemented as P3-004 scope.

## Decisions

### 1. Dedicated routes with the locale as a path segment — not Accept negotiation, not a query parameter

Two new routes extend the existing export surface:

- `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/locales/{locale}/export` (operationId `exportEnvironmentLocale`) — one locale across every namespace; namespace slugs are the top-level objects.
- `GET /v1/applications/{applicationSlug}/environments/{environmentSlug}/namespaces/{namespaceSlug}/locales/{locale}/export` (operationId `exportNamespaceLocale`) — one locale of one namespace; translation keys are the top-level objects.

The locale is a **path segment**, never a query parameter or Accept-header parameter. Rationale:

- The closed-query contract (`requireNoQueryParams`) is a ratified grant-independent validation rule (P2-009 round-1 quality minor 7); punching a `?locale=` hole in it for one endpoint would weaken the contract everywhere.
- Accept negotiation selects a *representation format*, not a *data scope*. Encoding a locale in `Accept: application/json; locale=en` would conflate two orthogonal concerns and break the existing negotiation state machine (`negotiateExportFormat`).
- A path segment matches how runtime loaders actually fetch translations (i18next: `/locales/{{lng}}/{{ns}}.json`), makes the locale visible in logs and caches, and gives each (scope, locale) pair its own URL — so HTTP caches key correctly without Vary extensions.

The format is **fixed** to `application/json` on these routes — there is no Accept negotiation. The convenience format's entire point is that runtime loaders consume plain JSON without vendor-media-type parsing. Accept-Encoding (gzip) negotiation, conditional requests, revision headers, and ETags are identical to the canonical export path.

### 2. Namespace slugs as top-level objects at the environment scope

At the environment scope (all namespaces), the top-level objects are namespace slugs:

```json
{
  "admin": { "title": "Title" },
  "app": { "hello": { "world": "Hello" }, "unicode": "Héllo Wörld 🎉" }
}
```

This prevents cross-namespace key collisions: `app/title` and `admin/title` are distinct keys in the storage model and must remain distinct in the export. At the namespace scope, keys are top-level (no namespace wrapper), matching the i18next per-namespace file model.

### 3. Missing values omitted, empty strings preserved, Unicode raw UTF-8

The projection rules (implemented in `assembleLocaleJSON` / `setLocalePath` in `internal/translations/locale_export.go`):

- **Missing values are OMITTED** — a key with no value in the requested locale does not appear at all (never `null`). A namespace with zero present values in the locale is omitted entirely. A declared locale with zero present values across the entire scope exports `{}`.
- **Empty strings are PRESERVED** — a present empty value renders as `""`, byte-distinct from an omitted key.
- **Unicode is raw UTF-8** — encoded through `canonical.Marshal`, which emits no `\uXXXX` escapes and performs no Unicode normalization.
- **Dotted keys become nested objects** — key `a.b.c` renders as `{"a":{"b":{"c":"v"}}}`.

### 4. Documented limitations: not round-trip-safe, dotted-key ambiguity

The format is explicitly a **convenience projection**, not a canonical representation:

- **Not round-trip-safe.** Nested objects cannot be flattened back to the original dotted keys unambiguously: `{"a":{"b":"v"}}` could have come from key `a.b` or from a literal structured value. Canonical imports (API-006) never accept this format — the import path accepts only the versioned canonical media types.
- **Dotted-prefix collisions.** When one key is a dotted prefix of another (e.g. `a` and `a.b` both present in the same locale), the nested structure cannot represent both. The collision resolves deterministically — keys are processed in ASCII sort order (a prefix always sorts before its extensions), and the **deeper path wins**: when a descent must pass through a node currently holding a leaf string, the leaf is replaced by an object. The result is lossy and irreversible.
- **Consecutive dots.** Keys with consecutive dots (`a..b`) produce empty path segments — valid JSON object names but not round-trippable.
- **No revisions, no missing-state, no cross-locale context.** The format carries only present string values for one locale. Consumers needing per-value revisions or missing-versus-empty distinction must use the canonical formats.

These limitations are documented in the OpenAPI path descriptions, the `internal/translations/locale_export.go` package comment, and this ADR.

### 5. Same consistent-read core, same revision vector, same disk-backed materialization

`ExportLocaleSnapshotFile` (internal/translations/locale_export.go) reads through the **same** repeatable-read transaction and vector read as the canonical exports (`readExportVectorTx`, `ListSnapshotKeys`, `ListSnapshotValues`), assembles and validates the same `canonical.Snapshot` (`assembleExportSnapshot` + `canonical.ValidateSnapshot`), and only then projects onto the requested locale. Authorization is `content.read` at the declared scope, fail-closed (AUTH-009) — identical to the canonical exports. The projection is pure computation after the read transaction commits.

The revision vector (Content-Revision, Structure-Revision, Export-Structure-Hash) is **the same** as the canonical export of the same scope — it describes the underlying snapshot, not the projection. The ETag uses the reserved `locale-json` format input in `canonical.ComputeETag` (ADR-0046 §4) over the locale-specific representation bytes, so locale export ETags differ from canonical ETags for the same scope (format is bound into algorithm v1). The validator cache key gains a `locale` field so two locales of the same scope never share a cache entry.

Materialization uses the same bounded, access-controlled temporary-file pattern as P3-002 (`materializeLocaleSnapshot` mirrors `materializeSnapshot`): the payload is written to a `snapshotfile.Manager`-owned file, hashed incrementally, sealed, and streamed by the handler with identity Content-Length or chunked gzip.

### 6. Undeclared locale answers 400 — no fallback

The requested locale must be one of the application's declared locales (checked against the ordered locale list read inside the snapshot transaction). An undeclared locale answers 400 `validation_failed` — the convenience format never silently falls back to another locale (DOM-009). A malformed locale tag is also 400 at grant-independent path validation (ADR-0007 grammar via `domain.ValidateLocale`).

## Alternatives considered

- **Accept negotiation on the existing export routes** (`Accept: application/json` selects the nested format): rejected because the format is per-locale and the existing routes have no locale dimension; adding `?locale=` would break the closed-query contract, and encoding the locale in the Accept header would conflate format negotiation with data scope.
- **Flat key format** (no nesting, dotted keys preserved verbatim): rejected — the API-007 requirement explicitly calls for nested JSON for runtime integration, and flat per-locale JSON is already trivially derivable from the canonical format by clients.
- **Reject exports on dotted-prefix collision** (400 instead of lossy projection): rejected — the task directs documenting the limitation rather than adding restrictions; a deterministic lossy projection with documented behavior is more useful for a convenience format than a hard failure, and the canonical formats remain available when losslessness matters.
- **In-memory marshaling without disk materialization**: rejected — the P3-002 bounded-memory discipline (API-003, SEC-004) applies to every export representation; a slow client must never hold a database snapshot or unbounded memory regardless of format.
