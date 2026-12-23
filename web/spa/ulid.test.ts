import { describe, expect, it } from 'vitest';
import { isValidULID, newULID, ulidTimestamp } from './ulid';

describe('ULID generation (API-008 idempotency keys)', () => {
  it('generates canonical uppercase ULIDs matching the contract pattern', () => {
    for (let index = 0; index < 200; index += 1) {
      const value = newULID(1_700_000_000_000 + index);
      expect(value).toMatch(/^[0-7][0-9A-HJKMNP-TV-Z]{25}$/);
      expect(isValidULID(value)).toBe(true);
      expect(value).toHaveLength(26);
    }
  });

  it('round-trips the 48-bit millisecond timestamp', () => {
    const now = 1_767_225_845_000; // 2026-01-01T00:00:45Z
    const value = newULID(now);
    expect(ulidTimestamp(value)).toBe(now);
  });

  it('never generates duplicate keys, including within one millisecond', () => {
    const seen = new Set<string>();
    for (let index = 0; index < 500; index += 1) {
      seen.add(newULID(1_700_000_000_000));
    }
    expect(seen.size).toBe(500);
  });

  it('generates monotonically increasing keys within one millisecond', () => {
    const first = newULID(1_700_000_000_000);
    const second = newULID(1_700_000_000_000);
    const third = newULID(1_700_000_000_000);
    expect(first < second).toBe(true);
    expect(second < third).toBe(true);
  });

  it('rejects non-canonical keys', () => {
    expect(isValidULID('lowercase-ulid-invalid')).toBe(false);
    expect(isValidULID('01ARZ3NDEKTSV4RRFFQ69G5FA')).toBe(false); // 25 chars
    expect(isValidULID('81ARZ3NDEKTSV4RRFFQ69G5FAV')).toBe(false); // first char > 7
    expect(isValidULID('01ARZ3NDEKTSV4RRFFQ69G5FAI')).toBe(false); // I is excluded
    expect(isValidULID('')).toBe(false);
  });

  it('rejects out-of-range timestamps', () => {
    expect(() => newULID(-1)).toThrow(RangeError);
    expect(() => newULID(2 ** 48)).toThrow(RangeError);
    expect(() => newULID(1.5)).toThrow(RangeError);
  });

  it('rejects decoding a non-ULID', () => {
    expect(() => ulidTimestamp('not-a-ulid')).toThrow(TypeError);
  });
});
