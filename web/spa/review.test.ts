// Unit tests for the P4-008 review state machine and pure helpers
// (web/spa/review.ts): the partial-values reassembly (contract item (b)),
// the API-008 apply classification and reducer transitions (replay, stale
// 409, payload-mismatch 409, expiry 410, network retry, double-submit
// prevention), and the desired-state assembly (DFF-007). The interactive
// behavior is verified end to end by the spa_diff_copy e2e suites.
import { describe, expect, it } from 'vitest';
import { ApiError } from './api';
import {
  buildDesiredState,
  classifyApplyFailure,
  copyApplyBody,
  isStaleKind,
  mergeDetailPage,
  reassembleDetails,
  reviewReducer,
  REVIEW_IDLE,
  type DiffDetailWire,
  type ReviewSession,
  type ReviewState,
} from './review';

const FRESH_KEY = '01ARZ3NDEKTSV4RRFFQ69G5FAV';
const SECOND_KEY = '01BX5ZZKBKACTAV9WEVGEMMVRZ';

function detail(
  key: string,
  locales: string[],
  changeType: DiffDetailWire['changeType'] = 'modification',
): DiffDetailWire {
  return {
    namespaceSlug: 'app',
    translationKey: key,
    changeType,
    values: locales.map((locale) => ({
      locale,
      changeType,
      sourceValue: `source-${locale}`,
      targetValue: `target-${locale}`,
      sourceValueRevision: '1',
      targetValueRevision: '1',
    })),
  };
}

function session(overrides: Partial<ReviewSession> = {}): ReviewSession {
  return {
    kind: 'copy',
    receipt: `r1_${'A'.repeat(43)}`,
    expiresAt: '2026-12-24T06:00:00.000Z',
    validitySeconds: 900,
    summary: { creations: 1, deletions: 0, modifications: 2, unchanged: 0 },
    details: [detail('a.key', ['en'])],
    nextCursor: null,
    keys: [],
    keysNextCursor: null,
    changeSetHash: 'sha256:abc',
    sourceContentRevision: '1',
    targetContentRevision: '2',
    structureRevision: '3',
    desiredPayload: null,
    sourceEnvironment: 'dev',
    targetEnvironment: 'prod',
    ...overrides,
  };
}

function reviewingState(overrides: Partial<ReviewSession> = {}): ReviewState {
  return reviewReducer(REVIEW_IDLE, {
    type: 'preview-succeeded',
    session: session(overrides),
  });
}

describe('partial-values reassembly (contract item (b))', () => {
  it('merges one key spanning a page boundary into a single complete detail', () => {
    // Page 1 carries the key's en+de cells, page 2 its fr cell: the key
    // appears on EVERY page its cells touch, each with a PARTIAL values
    // array. The reassembly concatenates them deduplicated by locale.
    const page1 = [detail('span.key', ['en', 'de'])];
    const page2 = [detail('span.key', ['fr'])];
    const merged = reassembleDetails([page1, page2]);
    expect(merged).toHaveLength(1);
    expect(merged[0]?.translationKey).toBe('span.key');
    expect(merged[0]?.values.map((value) => value.locale)).toEqual([
      'en',
      'de',
      'fr',
    ]);
  });

  it('deduplicates a locale that appears on two pages (first occurrence wins)', () => {
    const first = detail('dup.key', ['en']);
    const second = detail('dup.key', ['en', 'de']);
    second.values[0] = {
      ...second.values[0]!,
      sourceValue: 'CHANGED',
    };
    const merged = mergeDetailPage([first], [second]);
    expect(merged).toHaveLength(1);
    expect(merged[0]?.values.map((value) => value.locale)).toEqual([
      'en',
      'de',
    ]);
    expect(merged[0]?.values[0]?.sourceValue).toBe('source-en');
  });

  it('keeps distinct keys in first-seen order across pages', () => {
    const merged = reassembleDetails([
      [detail('b.key', ['en']), detail('a.key', ['en'])],
      [detail('c.key', ['en']), detail('a.key', ['de'])],
    ]);
    expect(merged.map((entry) => entry.translationKey)).toEqual([
      'b.key',
      'a.key',
      'c.key',
    ]);
    expect(merged[1]?.values.map((value) => value.locale)).toEqual([
      'en',
      'de',
    ]);
  });

  it('scopes the reassembly identity by namespace as well as key', () => {
    const other = detail('same.key', ['en']);
    other.namespaceSlug = 'admin';
    const merged = reassembleDetails([[detail('same.key', ['en'])], [other]]);
    expect(merged).toHaveLength(2);
  });
});

describe('classifyApplyFailure (registered error registry)', () => {
  it.each([
    ['receipt_stale', 409],
    ['revision_conflict', 409],
    ['receipt_expired', 409],
    ['receipt_hash_mismatch', 409],
    ['idempotency_payload_mismatch', 409],
    ['idempotency_key_expired', 410],
  ])('maps %s (status %i) onto its own kind', (code, status) => {
    const failure = classifyApplyFailure(
      new ApiError(status, code, `${code} message`),
    );
    expect(failure.kind).toBe(code);
    expect(failure.message).toBe(`${code} message`);
  });

  it('maps an unknown ApiError onto other', () => {
    const failure = classifyApplyFailure(
      new ApiError(500, 'internal_error', 'boom'),
    );
    expect(failure.kind).toBe('other');
  });

  it('maps a transport failure onto network (outcome unknown → retryable)', () => {
    expect(classifyApplyFailure(new TypeError('fetch failed')).kind).toBe(
      'network',
    );
    expect(classifyApplyFailure('not an error').kind).toBe('network');
  });

  it('classifies a replayed recorded failure identically to its first execution', () => {
    const failure = classifyApplyFailure(
      new ApiError(409, 'receipt_stale', 'replayed', { replayed: true }),
    );
    expect(failure.kind).toBe('receipt_stale');
  });
});

describe('isStaleKind', () => {
  it('treats every receipt/basis rejection as fresh-review-only', () => {
    expect(isStaleKind('receipt_stale')).toBe(true);
    expect(isStaleKind('revision_conflict')).toBe(true);
    expect(isStaleKind('receipt_expired')).toBe(true);
    expect(isStaleKind('receipt_hash_mismatch')).toBe(true);
    expect(isStaleKind('idempotency_payload_mismatch')).toBe(false);
    expect(isStaleKind('idempotency_key_expired')).toBe(false);
    expect(isStaleKind('network')).toBe(false);
    expect(isStaleKind('other')).toBe(false);
  });
});

describe('review reducer (API-008 + DFF-004)', () => {
  it('preview-succeeded enters reviewing with the session', () => {
    const state = reviewingState();
    expect(state.status).toBe('reviewing');
    if (state.status === 'reviewing') {
      expect(state.session.receipt).toBe(session().receipt);
      expect(state.notice).toBeNull();
    }
  });

  it('details-loaded merges the page and adopts a re-issued receipt', () => {
    const state = reviewingState({ nextCursor: 'cursor-1' });
    const next = reviewReducer(state, {
      type: 'details-loaded',
      page: [detail('span.key', ['fr'])],
      nextCursor: null,
      receipt: `r1_${'B'.repeat(43)}`,
      expiresAt: '2026-12-24T06:15:00.000Z',
    });
    expect(next.status).toBe('reviewing');
    if (next.status === 'reviewing') {
      expect(next.session.nextCursor).toBeNull();
      expect(next.session.receipt).toBe(`r1_${'B'.repeat(43)}`);
      expect(next.session.expiresAt).toBe('2026-12-24T06:15:00.000Z');
      const span = next.session.details.find(
        (entry) => entry.translationKey === 'span.key',
      );
      expect(span?.values.map((value) => value.locale)).toEqual(['fr']);
    }
  });

  it('keys-loaded appends key summary pages', () => {
    const state = reviewingState();
    const next = reviewReducer(state, {
      type: 'keys-loaded',
      page: [
        {
          namespaceSlug: 'app',
          translationKey: 'a.key',
          changeType: 'creation',
          createdValues: 2,
          modifiedValues: 0,
          deletedValues: 0,
          missingValues: 0,
          unchangedValues: 1,
        },
      ],
      nextCursor: 'keys-cursor-1',
    });
    expect(next.status).toBe('reviewing');
    if (next.status === 'reviewing') {
      expect(next.session.keys).toHaveLength(1);
      expect(next.session.keysNextCursor).toBe('keys-cursor-1');
    }
  });

  it('apply-started generates the in-flight state with the fresh key', () => {
    const next = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    expect(next.status).toBe('applying');
    if (next.status === 'applying') {
      expect(next.idempotencyKey).toBe(FRESH_KEY);
    }
  });

  it('double-submit prevention: apply-started is ignored while applying', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const again = reviewReducer(applying, {
      type: 'apply-started',
      freshKey: SECOND_KEY,
    });
    expect(again.status).toBe('applying');
    if (again.status === 'applying') {
      expect(again.idempotencyKey).toBe(FRESH_KEY);
    }
  });

  it('double-submit prevention: apply-started is ignored from stale/mismatch', () => {
    const stale = reviewReducer(
      reviewReducer(reviewingState(), {
        type: 'apply-started',
        freshKey: FRESH_KEY,
      }),
      {
        type: 'apply-failed',
        failure: { kind: 'receipt_stale', message: 'stale' },
      },
    );
    expect(stale.status).toBe('stale');
    const ignored = reviewReducer(stale, {
      type: 'apply-started',
      freshKey: SECOND_KEY,
    });
    expect(ignored.status).toBe('stale');
  });

  it('apply-succeeded shows the replayed notice on a replay', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const applied = reviewReducer(applying, {
      type: 'apply-succeeded',
      replayed: true,
    });
    expect(applied.status).toBe('applied');
    if (applied.status === 'applied') {
      expect(applied.replayed).toBe(true);
      expect(applied.notice).toContain('replayed');
    }
  });

  it('a network failure retains the exact key for an identical retry', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const retryable = reviewReducer(applying, {
      type: 'apply-failed',
      failure: { kind: 'network', message: 'fetch failed' },
    });
    expect(retryable.status).toBe('retryable');
    if (retryable.status === 'retryable') {
      expect(retryable.idempotencyKey).toBe(FRESH_KEY);
    }
    const retried = reviewReducer(retryable, { type: 'retry-apply' });
    expect(retried.status).toBe('applying');
    if (retried.status === 'applying') {
      expect(retried.idempotencyKey).toBe(FRESH_KEY);
    }
  });

  it.each([
    'receipt_stale',
    'revision_conflict',
    'receipt_expired',
    'receipt_hash_mismatch',
  ] as const)(
    'a %s apply failure surfaces the stale state whose only resolution is a fresh review',
    (kind) => {
      const applying = reviewReducer(reviewingState(), {
        type: 'apply-started',
        freshKey: FRESH_KEY,
      });
      const stale = reviewReducer(applying, {
        type: 'apply-failed',
        failure: { kind, message: `${kind} message` },
      });
      expect(stale.status).toBe('stale');
      if (stale.status === 'stale') {
        expect(stale.code).toBe(kind);
      }
      const fresh = reviewReducer(stale, { type: 'fresh-review' });
      expect(fresh).toEqual(REVIEW_IDLE);
    },
  );

  it('a payload-mismatch 409 surfaces the mismatch state', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const mismatch = reviewReducer(applying, {
      type: 'apply-failed',
      failure: {
        kind: 'idempotency_payload_mismatch',
        message: 'mismatch',
      },
    });
    expect(mismatch.status).toBe('mismatch');
    expect(reviewReducer(mismatch, { type: 'fresh-review' })).toEqual(
      REVIEW_IDLE,
    );
  });

  it('a 410 expiry surfaces the expired state and accepts a FRESH key (same session)', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const expired = reviewReducer(applying, {
      type: 'apply-failed',
      failure: { kind: 'idempotency_key_expired', message: 'expired' },
    });
    expect(expired.status).toBe('expired');
    // The 410 recovery re-applies the SAME session with a fresh key — the
    // receipt is still valid; the expired key is never silently re-executed.
    const reapplied = reviewReducer(expired, {
      type: 'apply-started',
      freshKey: SECOND_KEY,
    });
    expect(reapplied.status).toBe('applying');
    if (reapplied.status === 'applying') {
      expect(reapplied.idempotencyKey).toBe(SECOND_KEY);
      expect(reapplied.session.receipt).toBe(session().receipt);
    }
  });

  it('an in-flight apply cannot be dismissed (its outcome must be reported)', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    expect(reviewReducer(applying, { type: 'dismiss' })).toEqual(applying);
  });

  it('a replayed preview surfaces an error offering a fresh preview', () => {
    const failed = reviewReducer(REVIEW_IDLE, {
      type: 'preview-failed',
      failure: { kind: 'replayed', message: 'no receipt token' },
    });
    expect(failed.status).toBe('error');
    expect(reviewReducer(failed, { type: 'fresh-review' })).toEqual(
      REVIEW_IDLE,
    );
  });
});

describe('buildDesiredState (DFF-007 assembly)', () => {
  it('assembles every namespace sorted, every key sorted, and the exact locale set', () => {
    const document = buildDesiredState({
      application: 'acme',
      environment: 'prod',
      expectedContentRevision: '7',
      expectedStructureRevision: '3',
      locales: ['en', 'de'],
      namespaceSlugs: ['app', 'admin'],
      cells: [
        {
          namespaceSlug: 'app',
          translationKey: 'b.key',
          locale: 'en',
          value: 'B',
        },
        {
          namespaceSlug: 'app',
          translationKey: 'a.key',
          locale: 'de',
          value: null,
        },
        {
          namespaceSlug: 'app',
          translationKey: 'a.key',
          locale: 'en',
          value: '',
        },
      ],
    });
    expect(document.schemaVersion).toBe(1);
    expect(document.kind).toBe('desired-state');
    expect(document.target).toEqual({
      application: 'acme',
      environment: 'prod',
    });
    expect(document.expectedContentRevision).toBe('7');
    expect(document.namespaces.map((namespace) => namespace.slug)).toEqual([
      'admin',
      'app',
    ]);
    // The empty admin namespace is present with no keys.
    expect(document.namespaces[0]?.keys).toEqual([]);
    const app = document.namespaces[1];
    expect(app?.keys.map((key) => key.key)).toEqual(['a.key', 'b.key']);
    // Every values map contains EXACTLY the application locale set; missing
    // is null and present-empty stays "" (DOM-009).
    expect(app?.keys[0]?.values).toEqual({ en: '', de: null });
    expect(app?.keys[1]?.values).toEqual({ en: 'B', de: null });
  });

  it('ignores cells in locales outside the application set', () => {
    const document = buildDesiredState({
      application: 'acme',
      environment: 'prod',
      expectedContentRevision: '1',
      expectedStructureRevision: '1',
      locales: ['en'],
      namespaceSlugs: ['app'],
      cells: [
        {
          namespaceSlug: 'app',
          translationKey: 'a.key',
          locale: 'fr',
          value: 'ignored',
        },
      ],
    });
    expect(document.namespaces[0]?.keys).toEqual([]);
  });
});

describe('copyApplyBody', () => {
  it('assembles the registered copy-apply-v1 bindings of the session', () => {
    expect(copyApplyBody(session())).toEqual({
      schemaVersion: 1,
      kind: 'copy-apply',
      sourceContentRevision: '1',
      targetContentRevision: '2',
      structureRevision: '3',
      changeSetHash: 'sha256:abc',
    });
  });
});
