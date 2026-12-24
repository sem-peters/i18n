// Canonical JSON (CJSONv1) serialization for the SPA's diff/copy/replace
// review workflows (P4-008, requirements CLT-003, API-008, DFF-004).
//
// The server hashes the EXACT wire bytes of the canonical-body requests — the
// copy-apply body (idempotency.HashCanonicalJSONBody →
// canonical.ValidateCanonicalBytes) and the exact-replace desired-state
// payload (the registered desiredPayloadHash over the wire bytes, P3-006 /
// ADR-0045) — and rejects non-canonical bytes (invalid_canonical_json). The
// SPA must therefore serialize these bodies itself in strict CJSONv1:
//
//   - object keys sorted by UTF-16 code units (JavaScript's default sort),
//   - no insignificant whitespace,
//   - JSON.stringify string escaping (the server's validateEscapes accepts
//     exactly the JSON.stringify escape set),
//   - integers rendered without decoration (JSON.stringify number form;
//     every number this SPA serializes is a small non-negative integer —
//     schemaVersion — so the safe-number profile holds).
//
// Arrays keep their caller-given order (canonical JSON never re-sorts
// arrays): the desired-state document's locales (application order),
// namespaces (sorted by slug), and keys (sorted) are ordered by the assembler
// (web/spa/review.ts buildDesiredState), not here.
//
// The algorithm mirrors web/e2e/driver.mjs canonicalStringify, which the e2e
// scenarios use to produce canonical bytes the server accepts — the two
// implementations are pinned against each other by the e2e suites driving
// the real bundle.

/** isPlainObject reports whether value is a non-null, non-array object. */
function isPlainObject(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/**
 * canonicalStringify renders one JSON value as strict CJSONv1 bytes (as a
 * string). Object keys are sorted by UTF-16 code units; undefined object
 * values are omitted and undefined array elements become null, matching
 * JSON.stringify semantics. Throws a TypeError on values JSON cannot
 * represent (functions, symbols, bigint, circular structures).
 */
export function canonicalStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') {
    if (typeof value === 'bigint') {
      throw new TypeError('canonicalStringify: bigint is not representable');
    }
    if (typeof value === 'function' || typeof value === 'symbol') {
      throw new TypeError(
        `canonicalStringify: ${typeof value} is not representable`,
      );
    }
    if (typeof value === 'number' && !Number.isFinite(value)) {
      throw new TypeError('canonicalStringify: non-finite number');
    }
    // undefined at the top level mirrors JSON.stringify: no output. Callers
    // never do this; keep the behavior explicit rather than implicit.
    if (value === undefined) {
      throw new TypeError('canonicalStringify: undefined is not representable');
    }
    return JSON.stringify(value);
  }
  if (Array.isArray(value)) {
    const items = value.map((item) =>
      item === undefined ? 'null' : canonicalStringify(item),
    );
    return `[${items.join(',')}]`;
  }
  if (isPlainObject(value)) {
    const keys = Object.keys(value).sort();
    const parts: string[] = [];
    for (const key of keys) {
      const item = value[key];
      if (item === undefined) {
        continue;
      }
      parts.push(`${JSON.stringify(key)}:${canonicalStringify(item)}`);
    }
    return `{${parts.join(',')}}`;
  }
  throw new TypeError('canonicalStringify: unsupported value');
}
