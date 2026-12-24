// Unit tests for the SPA's CJSONv1 serializer (web/spa/canonicaljson.ts).
// The server hashes the EXACT wire bytes of the canonical-body requests and
// rejects non-canonical bytes (invalid_canonical_json), so these tests pin
// the serialization contract: keys sorted by UTF-16 code units, no
// insignificant whitespace, JSON.stringify escaping, and the representability
// errors. The algorithm is pinned against web/e2e/driver.mjs
// canonicalStringify by the e2e suites driving the real bundle.
import { describe, expect, it } from 'vitest';
import { canonicalStringify } from './canonicaljson';

describe('canonicalStringify (CJSONv1)', () => {
  it('sorts object keys by UTF-16 code units', () => {
    expect(canonicalStringify({ b: 1, a: 2, A: 3 })).toBe(
      '{"A":3,"a":2,"b":1}',
    );
  });

  it('renders no insignificant whitespace', () => {
    expect(canonicalStringify({ schemaVersion: 1, kind: 'copy-apply' })).toBe(
      '{"kind":"copy-apply","schemaVersion":1}',
    );
  });

  it('keeps array order (canonical JSON never re-sorts arrays)', () => {
    expect(canonicalStringify({ locales: ['de', 'en'] })).toBe(
      '{"locales":["de","en"]}',
    );
  });

  it('uses JSON.stringify string escaping', () => {
    expect(canonicalStringify({ key: 'a"b\\c\nd' })).toBe(
      '{"key":"a\\"b\\\\c\\nd"}',
    );
  });

  it('renders null, booleans, and integers without decoration', () => {
    expect(
      canonicalStringify({ a: null, b: true, c: false, d: 0, e: 42 }),
    ).toBe('{"a":null,"b":true,"c":false,"d":0,"e":42}');
  });

  it('omits undefined object values and renders undefined array elements as null', () => {
    expect(canonicalStringify({ a: undefined, b: 1 })).toBe('{"b":1}');
    expect(canonicalStringify([1, undefined, 2])).toBe('[1,null,2]');
  });

  it('round-trips a desired-state document byte-exactly', () => {
    const document = {
      schemaVersion: 1,
      kind: 'desired-state',
      target: { application: 'acme', environment: 'prod' },
      expectedContentRevision: '7',
      expectedStructureRevision: '3',
      locales: ['en', 'de'],
      namespaces: [
        {
          slug: 'app',
          keys: [{ key: 'a.key', values: { en: 'Hello', de: null } }],
        },
      ],
    };
    const bytes = canonicalStringify(document);
    expect(JSON.parse(bytes)).toEqual(document);
    // Re-serializing the parsed document yields the identical bytes — the
    // property the exact-replace preview/apply byte binding relies on.
    expect(canonicalStringify(JSON.parse(bytes))).toBe(bytes);
  });

  it('rejects values JSON cannot represent', () => {
    expect(() => canonicalStringify(undefined)).toThrow(TypeError);
    expect(() => canonicalStringify(10n)).toThrow(TypeError);
    expect(() => canonicalStringify(() => undefined)).toThrow(TypeError);
    expect(() => canonicalStringify(Symbol('x'))).toThrow(TypeError);
    expect(() => canonicalStringify(Number.NaN)).toThrow(TypeError);
    expect(() => canonicalStringify(Number.POSITIVE_INFINITY)).toThrow(
      TypeError,
    );
  });
});
