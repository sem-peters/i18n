// ULID generation and validation for the SPA's API-008 idempotency keys.
//
// The contract (docs/contract/defaults-v1.json, API-008) requires caller-
// supplied idempotency keys as uppercase Crockford-base32 ULIDs matching
// ^[0-7][0-9A-HJKMNP-TV-Z]{25}$: a 48-bit millisecond timestamp plus 80 bits
// of randomness. The server rejects keys more than 300 seconds in the future
// (idempotency_clock_skew), so the generator's clock is injectable — the
// production entry point wires Date.now, and tests wire a fixed clock.

const CROCKFORD = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

const ULID_PATTERN = /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/;

/** isValidULID reports whether value is a canonical uppercase ULID. */
export function isValidULID(value: string): boolean {
  return ULID_PATTERN.test(value);
}

function encodeTime(now: number, length: number): string {
  let remaining = now;
  let encoded = '';
  for (let index = length - 1; index >= 0; index -= 1) {
    const digit = remaining % 32;
    encoded = CROCKFORD.charAt(digit) + encoded;
    remaining = (remaining - digit) / 32;
  }
  return encoded;
}

// Monotonic state: within one millisecond the 80-bit random component (16
// base-32 digits) increments with carry at 32 so keys generated in the same
// tick still sort in generation order (the reference ULID monotonicity
// property). Across milliseconds a fresh random component is drawn.
let lastTime = -1;
let lastDigits: number[] = [];

function nextDigits(now: number): number[] {
  if (now !== lastTime) {
    lastTime = now;
    const bytes = new Uint8Array(16);
    crypto.getRandomValues(bytes);
    lastDigits = Array.from(bytes, (byte) => byte % 32);
    return lastDigits;
  }
  const next = [...lastDigits];
  // Increment with carry at 32. If the carry propagates through all 16
  // digits the 80-bit random space for this millisecond is exhausted
  // (2^80 increments within one ms — unreachable in practice); draw a fresh
  // random component rather than emitting a duplicate key.
  let overflowed = true;
  for (let index = next.length - 1; index >= 0; index -= 1) {
    const digit = ((next[index] ?? 0) + 1) % 32;
    next[index] = digit;
    if (digit !== 0) {
      overflowed = false;
      break;
    }
  }
  if (overflowed) {
    const bytes = new Uint8Array(16);
    crypto.getRandomValues(bytes);
    lastDigits = Array.from(bytes, (byte) => byte % 32);
    return lastDigits;
  }
  lastDigits = next;
  return next;
}

function encodeDigits(digits: number[]): string {
  let encoded = '';
  for (const digit of digits) {
    encoded += CROCKFORD.charAt(digit);
  }
  return encoded;
}

/**
 * newULID returns a fresh monotonic ULID for the given millisecond timestamp
 * (defaults to the wall clock). The timestamp must be a non-negative integer
 * within the 48-bit ULID time range.
 */
export function newULID(now: number = Date.now()): string {
  if (!Number.isInteger(now) || now < 0 || now > 2 ** 48 - 1) {
    throw new RangeError(`ULID timestamp out of range: ${now}`);
  }
  return encodeTime(now, 10) + encodeDigits(nextDigits(now));
}

/** ulidTimestamp decodes the millisecond timestamp of a canonical ULID. */
export function ulidTimestamp(value: string): number {
  if (!isValidULID(value)) {
    throw new TypeError(`not a canonical ULID: ${value}`);
  }
  let timestamp = 0;
  for (let index = 0; index < 10; index += 1) {
    timestamp = timestamp * 32 + CROCKFORD.indexOf(value.charAt(index));
  }
  return timestamp;
}
