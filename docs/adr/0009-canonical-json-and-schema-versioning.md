# ADR 0009: Canonical JSON/NDJSON, property names, revisions, and schema versions

- **Status:** Decided for the v1 contract baseline; production codecs and generated clients are pending.
- **Date:** 2026-12-21
- **Requirements:** API-001, API-002, API-006, API-007, API-008, DOM-008, DOM-009, DOM-011, DFF-007; specification section 14 item 4

## Context

Machine imports, payload hashes, receipts, ETags, and retries require byte-deterministic semantics. Nested per-locale convenience JSON cannot represent every approved state without ambiguity.

## Decision

### 1. Formats and property names

- Canonical media types are `application/vnd.i18n.canonical+json; schema=1` and `application/vnd.i18n.canonical+ndjson; schema=1`.
- Every canonical document and every NDJSON record has integer `schemaVersion` (currently `1`) and a string `kind`. Schemas are closed: `additionalProperties: false` unless a map is explicitly defined.
- Property names are lowerCamelCase ASCII. Fixed names are normative in `docs/contract/schemas/`; notable names are `schemaVersion`, `kind`, `revisionVector`, `contentRevision`, `structureRevision`, `exportStructureHash`, `namespaces`, `keys`, `values`, `revisions`, `payloadHash`, `changeSetHash`, `resultExpired`, and `idempotencyKey`. ADR 0018 rules that specification prose `result_expired` maps to canonical `resultExpired`; stable CLI JSON uses the same spelling and only human/table output uses `result_expired=true|false`.
- Unsigned 64-bit revisions and sequences are decimal strings matching `0|[1-9][0-9]*`, never JSON numbers. This avoids JavaScript precision loss. Schema versions, counts, and HTTP statuses are nonnegative safe integers.
- SHA-256 values use `sha256:` followed by 64 lowercase hexadecimal characters. Timestamps are RFC 3339 UTC strings with millisecond precision; expiry arithmetic uses integer Unix milliseconds.

### 2. Canonical JSON profile (CJSONv1)

CJSONv1 is RFC 8785 JSON Canonicalization Scheme restricted to the contract data model:

1. Input is valid UTF-8 JSON with no BOM, no duplicate object names, no unknown fields, and no unpaired UTF-16 surrogate escapes.
2. Output is UTF-8 with no whitespace or trailing newline for a JSON document. Object names are sorted by UTF-16 code units as required by RFC 8785. Contract object names are ASCII by schema, so this is also ascending ASCII order.
3. Strings use the RFC 8785/ECMAScript escaping rules. Translation values themselves are never normalized: CRLF, LF, whitespace, markup, Unicode, and empty strings remain exact.
4. Contract numbers are limited to integers safely representable by ECMAScript (`-2^53+1` through `2^53-1`); schemas usually narrow this to nonnegative values. Floating point, exponent forms, negative zero, and integers outside that range are invalid in canonical input. Revisions are strings.
5. Parsing and schema validation precede hashing. Semantic validation includes exact locale sets, unique keys/namespaces, revision ranges, and UTF-8 value byte limits; JSON Schema alone is not sufficient.
6. `payloadSha256` for a JSON body is `sha256:` plus lowercase hex of SHA-256 over the CJSONv1 bytes.

Implementations should use an RFC 8785 library plus the contract restrictions rather than relying on a language's default JSON encoder. Golden vectors in `docs/contract/fixtures/` are authoritative examples.

### 3. NDJSON framing and hashing

- Each record is one complete CJSONv1 object followed by exactly one LF (`0x0a`). The final LF is required. Blank lines, CRLF, BOM, pretty printing, and concatenated JSON values are invalid.
- The first record is the versioned header for the document kind. Subsequent records are versioned key/value records. Header locale and namespace declarations make empty namespaces explicit.
- NDJSON idempotency body hashing is streaming and unambiguous: for each record, hash `uint32-big-endian byte-length || cjson-record-bytes`, excluding the LF. The canonical request envelope also includes `recordCount`, media type, and schema version. JSON and NDJSON therefore have different idempotency body hashes; they are not silently interchangeable for retry or receipt binding.
- An export representation hash is different: it is SHA-256 over the actual uncompressed response bytes, including NDJSON LF bytes. ADR 0009's ETag algorithm names this `representationSha256` to prevent confusion with an idempotency `payloadSha256`.

### 4. Missing, empty, omitted, and null

- In a `values` map, a JSON string (including `""`) means present with exact content; JSON `null` means missing.
- An omitted key in an upsert changes nothing. An omitted key in a complete exact-replace desired state deletes that environment-local key.
- Every namespace and every locale must be explicit in exact-replace desired state. An omitted namespace or locale is a validation error, not missing data.
- A present key whose values are all `null` remains present. Key presence is represented by the key object/record itself.
- An omitted optional object property is not interchangeable with an explicit null property. Required properties may not be omitted; nullable properties must be present with null when the schema says so.
- Convenience per-locale JSON omits missing values and retains empty strings. It is not round-trip-safe and cannot disambiguate every literal dotted key; it is never accepted for machine import.

### 5. Snapshot revision vector and export-structure hash

A canonical snapshot contains:

```json
{
  "contentRevision": "42",
  "structureRevision": "7",
  "exportStructureHash": "sha256:<64 lowercase hex>"
}
```

inside `revisionVector`. Each exported key also has a `revisions` map with exactly the same locale set as `values`; each value revision is an unsigned decimal string, including for a missing cell.

Compute `exportStructureHash` as SHA-256 over CJSONv1 of:

```json
{
  "schemaVersion": 1,
  "kind": "export-structure",
  "locales": ["<application order>"],
  "namespaces": ["<unique namespace slugs sorted ascending ASCII>"]
}
```

Environment order is excluded. Ordered-language changes and namespace-set changes alter the hash. Environment-only reordering increments `structureRevision` but does not alter `exportStructureHash`. Because the canonical body embeds `structureRevision`, its actual representation bytes, representation hash, and ETag may change under the exact-byte rule in section 6; API-002's “need not change” is not a stability guarantee.

### 6. Strong exact-byte ETag algorithm v1

**ADR 0019 controls and withdraws the projected ETag-v2 input**; ADR 0017 is non-normative background. ADR 0009 is cited only for still-active canonical schema/versioning rules. Strong validators must represent actual bytes, never a projected hash for different bytes. For an uncompressed representation, compute `representationSha256` over the exact response bytes, then compute SHA-256 over CJSONv1 of:

```json
{
  "schemaVersion": 1,
  "kind": "export-etag",
  "exportSchemaVersion": "<actual canonical export schema version>",
  "target": {
    "application": "<slug>",
    "environment": "<slug>",
    "namespace": "<slug or null>"
  },
  "format": "<canonical-json | canonical-ndjson | locale-json>",
  "contentRevision": "<decimal string>",
  "exportStructureHash": "sha256:<hex>",
  "representationSha256": "sha256:<hex>"
}
```

The base identifier is `v1-` plus the lowercase hex digest. Emit a strong `ETag: "v1-<hex>"` for the uncompressed representation and the corresponding `ETag: W/"v1-<hex>"` for gzip, with `Vary: Accept-Encoding`. Conditional GET/HEAD uses HTTP weak comparison for `If-None-Match` in both variants.

`representationSha256` includes the actual embedded `structureRevision` and NDJSON LF bytes. Any `exportIncarnationHash` is HELD and is not part of the active baseline. Environment-only reorder **may change the ETag**: generate the actual body with the new `structureRevision`, expect a different representation hash and ETag, and return **200 with the new body** for the old validator rather than a stale-body 304. A request with the new current validator may return 304. `exportStructureHash` remains unchanged. API-002's “need not change” is not a stability guarantee.

**HELD:** any incarnation-coherence rule, revision-domain/tombstone design, or `exportIncarnationHash` requires an ADR 0019-approved revision-domain key table and plan phase/DEP placement; none is active here. The active rule is exact-byte hashing only. Return `Content-Revision`, `Structure-Revision`, and `Export-Structure-Hash` headers with every snapshot. A 304 carries the applicable ETag and current revision headers and no payload. Body, validator, and revision headers must describe the same snapshot; see ADR 0019 for controlling coherence and recovery rules.

### 7. Exact-replace desired state and receipts

- Desired state targets one whole environment in the same application; it is never another environment's snapshot.
- The header/document declares the complete ordered locale list and complete namespace set. Every included key explicitly contains every locale as a string or null. Empty namespaces are declared and have no key records.
- Omitted keys delete; omitted namespaces/locales reject the complete request. All-null keys remain present. Namespaces and languages themselves are not created or deleted.
- Small-upsert limits do not apply; streamed/staged input remains bounded by the published temporary-storage and timeout limits.
- `desiredPayloadHash` is the canonical body hash for the actual JSON or NDJSON representation, using the algorithms above. A receipt therefore binds representation as well as content. Changing representation requires a fresh preview; reusing an idempotency key across representations is a payload mismatch.
- An exact-replace receipt binds operation, application/target/scope, target content revision, application structure revision, `desiredPayloadHash`, and `changeSetHash`. It has no source-environment revision. Copy receipts additionally bind source and target content revisions and their immediate-predecessor relationship.
- Receipt validity is exactly 900 seconds from `issuedAt`. Record retention never extends it. First-time apply revalidates current authorization, receipt, revisions, and hashes in the transaction; a completed matching API-008 retry is looked up before those stale checks.

### 8. Schema-version mechanics

`schemaVersion` is a closed-schema format version, independent of the OpenAPI document version. Any change to a canonical shape—including an additive property—increments the integer version because old validators reject unknown fields and hashes must not change silently. The media-type `schema` parameter selects the version. Servers must keep a prior version available for at least one minor release during migration and publish deprecation notes; clients must not send a newer version without negotiation.

New structured-error codes may be added without changing the error envelope version; clients must handle an unknown code conservatively. Export ETags include the export schema version and the separate exact-byte ETag algorithm version (currently 1). A future incompatible HTTP API major requires a new route major and ADR rather than silently reusing `/v1` semantics.

The normative files are `common-v1`, `snapshot-v1`, `upsert-v1`, `desired-state-v1`, their NDJSON record schemas, `error-v1`, `idempotent-replay-v1`, and the golden fixtures under `docs/contract/`.

## Consequences

- Clients can reproduce hashes and detect any payload or structure change.
- Missing, empty, omitted, and all-null states remain lossless.
- Closed schemas and explicit representation binding are stricter than convenient nested JSON, intentionally.
- Schema migration requires simultaneous codec, OpenAPI, generated-client, fixture, and compatibility work.

## Verification required later

Run CJSON/RFC vectors, duplicate/unknown/malformed input tests, JSON and NDJSON golden hashes, missing/empty/Unicode/CRLF cases, revision/ETag and structure-reorder cases, exact-replace desired-state matrices, and current/previous schema compatibility tests. The standalone contract validator checks fixtures only; it is not production codec or dual-database evidence.
