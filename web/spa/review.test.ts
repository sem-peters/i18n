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
  collectNamespaceCells,
  copyApplyBody,
  DESIRED_STATE_FETCH_CONCURRENCY,
  detailKey,
  isStaleKind,
  mergeDetailPage,
  reassembleDetails,
  reviewFocusTarget,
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
  // The reducer guards preview-succeeded to the previewing state (fix-round
  // minor, editing.ts's pattern), so the helper walks the real transition
  // path: idle → previewing → reviewing.
  const previewing = reviewReducer(REVIEW_IDLE, { type: 'preview-started' });
  return reviewReducer(previewing, {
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

  it('F-1 pin: the ab/c vs a/bc concatenation-collision pair yields TWO distinct rows with all cells', () => {
    // Both pairs are valid per the DOM-005 slug grammar
    // (^[a-z0-9]+(?:-[a-z0-9]+)*$) and the DOM-007 key grammar
    // (^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,253}[A-Za-z0-9])?$); a bare
    // namespaceSlug+translationKey concatenation maps both to "abc" and
    // would silently merge them, dropping same-locale cells. The JSON-pair
    // composite key is injective (uniquely decodable encoding), so the two
    // keys stay distinct with every cell intact.
    const abC = detail('c', ['en', 'de']);
    abC.namespaceSlug = 'ab';
    const aBc = detail('bc', ['en', 'fr']);
    aBc.namespaceSlug = 'a';
    expect(detailKey(abC)).not.toBe(detailKey(aBc));

    const merged = reassembleDetails([[abC], [aBc]]);
    expect(merged).toHaveLength(2);
    const rowAbC = merged.find(
      (entry) => entry.namespaceSlug === 'ab' && entry.translationKey === 'c',
    );
    const rowABc = merged.find(
      (entry) => entry.namespaceSlug === 'a' && entry.translationKey === 'bc',
    );
    expect(rowAbC?.values.map((value) => value.locale)).toEqual(['en', 'de']);
    expect(rowABc?.values.map((value) => value.locale)).toEqual(['en', 'fr']);
  });

  it('F-1 pin: the collision pair stays distinct when their cells span pages and share a locale', () => {
    // The dangerous shape: both keys carry an en cell on different pages —
    // under the colliding key the first-wins dedup would drop one key's en
    // cell silently.
    const abCPage1 = detail('c', ['en']);
    abCPage1.namespaceSlug = 'ab';
    const abCPage2 = detail('c', ['de']);
    abCPage2.namespaceSlug = 'ab';
    const aBcPage1 = detail('bc', ['en']);
    aBcPage1.namespaceSlug = 'a';
    const merged = reassembleDetails([[abCPage1, aBcPage1], [abCPage2]]);
    expect(merged).toHaveLength(2);
    for (const entry of merged) {
      expect(entry.values.map((value) => value.locale).sort()).toEqual(
        entry.namespaceSlug === 'ab' ? ['de', 'en'] : ['en'],
      );
    }
  });

  it('mergeDetailPage shares untouched entries (immutable update — no quadratic re-copy)', () => {
    const existing = [detail('a.key', ['en']), detail('b.key', ['en'])];
    const page = [detail('b.key', ['de']), detail('c.key', ['en'])];
    const merged = mergeDetailPage(existing, page);
    expect(merged).toHaveLength(3);
    // The untouched a.key entry keeps its object AND values-array identity;
    // only the touched b.key entry is re-allocated.
    expect(merged[0]).toBe(existing[0]);
    expect(merged[0]?.values).toBe(existing[0]?.values);
    expect(merged[1]).not.toBe(existing[1]);
    expect(merged[1]?.values.map((value) => value.locale)).toEqual([
      'en',
      'de',
    ]);
    // The input array is not mutated.
    expect(existing).toHaveLength(2);
    expect(existing[1]?.values.map((value) => value.locale)).toEqual(['en']);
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

  it('requires status AND code to match (a misfilled response is not the registered rejection)', () => {
    // Fix-round minor, mirroring editing.ts classifySaveFailure: a 500
    // carrying code receipt_stale must NOT drive the fresh-review-only
    // stale state, and a 409 carrying the 410 code must not drive the
    // expired state.
    expect(
      classifyApplyFailure(new ApiError(500, 'receipt_stale', 'misfilled'))
        .kind,
    ).toBe('other');
    expect(
      classifyApplyFailure(
        new ApiError(409, 'idempotency_key_expired', 'misfilled'),
      ).kind,
    ).toBe('other');
    expect(
      classifyApplyFailure(new ApiError(410, 'receipt_stale', 'misfilled'))
        .kind,
    ).toBe('other');
    expect(
      classifyApplyFailure(new ApiError(400, 'revision_conflict', 'misfilled'))
        .kind,
    ).toBe('other');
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

  it('apply-succeeded shows the replayed notice with the ORIGINAL recorded result', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const applied = reviewReducer(applying, {
      type: 'apply-succeeded',
      replayed: true,
      originalStatus: 200,
      operation: 'copyPrevious',
    });
    expect(applied.status).toBe('applied');
    if (applied.status === 'applied') {
      expect(applied.replayed).toBe(true);
      expect(applied.originalStatus).toBe(200);
      expect(applied.operation).toBe('copyPrevious');
      // D-09: the replay notice shows the ORIGINAL result, not a fixed
      // sentence (fix-round ux minor).
      expect(applied.notice).toContain('replayed');
      expect(applied.notice).toContain('200');
      expect(applied.notice).toContain('copyPrevious');
    }
  });

  it('apply-succeeded on a first execution shows the plain Applied notice', () => {
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const applied = reviewReducer(applying, {
      type: 'apply-succeeded',
      replayed: false,
      originalStatus: null,
      operation: 'copyPrevious',
    });
    expect(applied.status).toBe('applied');
    if (applied.status === 'applied') {
      expect(applied.notice).toBe('Applied.');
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

  it('an in-flight apply cannot be abandoned (fresh-review is ignored while applying)', () => {
    // The removed dismiss action lived here; the surviving resolution
    // paths are guarded the same way — an in-flight apply's outcome must be
    // reported, never orphaned.
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    expect(reviewReducer(applying, { type: 'fresh-review' })).toEqual(applying);
  });

  it('a replayed preview surfaces an error offering a fresh preview', () => {
    const previewing = reviewReducer(REVIEW_IDLE, { type: 'preview-started' });
    const failed = reviewReducer(previewing, {
      type: 'preview-failed',
      message: 'no receipt token',
    });
    expect(failed.status).toBe('error');
    if (failed.status === 'error') {
      expect(failed.message).toBe('no receipt token');
    }
    expect(reviewReducer(failed, { type: 'fresh-review' })).toEqual(
      REVIEW_IDLE,
    );
  });

  it('guards preview transitions per editing.ts (fix-round minor)', () => {
    // preview-started never interrupts an in-flight preview or apply.
    const previewing = reviewReducer(REVIEW_IDLE, { type: 'preview-started' });
    expect(reviewReducer(previewing, { type: 'preview-started' })).toEqual(
      previewing,
    );
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    expect(reviewReducer(applying, { type: 'preview-started' })).toEqual(
      applying,
    );
    // preview-succeeded/preview-failed only land from previewing.
    expect(
      reviewReducer(REVIEW_IDLE, {
        type: 'preview-succeeded',
        session: session(),
      }),
    ).toEqual(REVIEW_IDLE);
    expect(
      reviewReducer(REVIEW_IDLE, {
        type: 'preview-failed',
        message: 'late failure',
      }),
    ).toEqual(REVIEW_IDLE);
    expect(
      reviewReducer(reviewingState(), {
        type: 'preview-failed',
        message: 'late failure',
      }),
    ).toEqual(reviewingState());
  });

  it('F-2 pin: details-loaded MERGES an overlapping key across pages into ONE complete row', () => {
    // The mutation-check target (tests-review finding 1): the incoming page
    // OVERLAPS an existing key — span.key already holds en+de, the page
    // carries its fr cell. An append-instead-of-merge regression at the
    // reducer wiring produces TWO span.key rows and fails this test.
    const state = reviewingState({
      details: [detail('span.key', ['en', 'de'])],
      nextCursor: 'cursor-1',
    });
    const next = reviewReducer(state, {
      type: 'details-loaded',
      page: [detail('span.key', ['fr'])],
      nextCursor: null,
    });
    expect(next.status).toBe('reviewing');
    if (next.status === 'reviewing') {
      const spanRows = next.session.details.filter(
        (entry) => entry.translationKey === 'span.key',
      );
      expect(spanRows).toHaveLength(1);
      expect(spanRows[0]?.values.map((value) => value.locale)).toEqual([
        'en',
        'de',
        'fr',
      ]);
      expect(next.session.details).toHaveLength(1);
    }
  });

  it('inspection transitions are refused outside reviewing (consumed/stale receipt)', () => {
    // Fix-round ux minor: after an apply the receipt is consumed
    // (server-proven deterministic 409) — the reducer refuses the
    // details-loaded/keys-loaded transitions in the settled states, matching
    // the disabled inspection controls.
    const applying = reviewReducer(reviewingState(), {
      type: 'apply-started',
      freshKey: FRESH_KEY,
    });
    const applied = reviewReducer(applying, {
      type: 'apply-succeeded',
      replayed: false,
      originalStatus: null,
      operation: 'copyPrevious',
    });
    expect(
      reviewReducer(applied, {
        type: 'details-loaded',
        page: [detail('late.key', ['en'])],
        nextCursor: null,
      }),
    ).toEqual(applied);
    expect(
      reviewReducer(applied, {
        type: 'keys-loaded',
        page: [
          {
            namespaceSlug: 'app',
            translationKey: 'late.key',
            changeType: 'creation',
            createdValues: 1,
            modifiedValues: 0,
            deletedValues: 0,
            missingValues: 0,
            unchangedValues: 0,
          },
        ],
        nextCursor: null,
      }),
    ).toEqual(applied);
    const stale = reviewReducer(applying, {
      type: 'apply-failed',
      failure: { kind: 'receipt_stale', message: 'stale' },
    });
    expect(
      reviewReducer(stale, {
        type: 'details-loaded',
        page: [detail('late.key', ['en'])],
        nextCursor: null,
      }),
    ).toEqual(stale);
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

describe('collectNamespaceCells (F-6 bounded-parallel assembly)', () => {
  it('completes at scale without RangeError and with bounded concurrency', async () => {
    // 200 namespaces x 1000 cells = 200,000 cells — past the V8 spread
    // argument limit (~125k) that made cells.push(...namespaceCells) throw
    // RangeError. The pool must bound the in-flight fetches at the
    // concurrency limit while delivering every cell.
    const namespaceSlugs = Array.from(
      { length: 200 },
      (_, index) => `ns-${String(index).padStart(3, '0')}`,
    );
    let inFlight = 0;
    let maxInFlight = 0;
    const fetchCells = async (slug: string): Promise<string[]> => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      // Yield so the workers actually interleave.
      await new Promise((resolve) => setTimeout(resolve, 0));
      inFlight -= 1;
      return Array.from(
        { length: 1000 },
        (_, index) => `${slug}/cell-${index}`,
      );
    };
    const cells = await collectNamespaceCells(
      namespaceSlugs,
      fetchCells,
      DESIRED_STATE_FETCH_CONCURRENCY,
    );
    expect(cells).toHaveLength(200_000);
    expect(maxInFlight).toBeLessThanOrEqual(DESIRED_STATE_FETCH_CONCURRENCY);
    expect(maxInFlight).toBeGreaterThan(1); // genuinely parallel
    // Every namespace contributed all of its cells (order is not asserted —
    // the pool interleaves; buildDesiredState sorts deterministically).
    const seen = new Set(cells);
    expect(seen.size).toBe(200_000);
    expect(seen.has('ns-000/cell-0')).toBe(true);
    expect(seen.has('ns-199/cell-999')).toBe(true);
  });

  it('respects a concurrency of 1 (serial) and an empty namespace list', async () => {
    let inFlight = 0;
    let maxInFlight = 0;
    const fetchCells = async (slug: string): Promise<string[]> => {
      inFlight += 1;
      maxInFlight = Math.max(maxInFlight, inFlight);
      await new Promise((resolve) => setTimeout(resolve, 0));
      inFlight -= 1;
      return [`${slug}/cell`];
    };
    const cells = await collectNamespaceCells(['a', 'b', 'c'], fetchCells, 1);
    expect(cells).toEqual(['a/cell', 'b/cell', 'c/cell']);
    expect(maxInFlight).toBe(1);
    expect(await collectNamespaceCells([], fetchCells, 6)).toEqual([]);
  });

  it('propagates a fetch failure', async () => {
    await expect(
      collectNamespaceCells(['a'], () => Promise.reject(new Error('boom')), 6),
    ).rejects.toThrow('boom');
  });
});

describe('reviewFocusTarget (F-4 deliberate focus mapping)', () => {
  it('moves focus to the alert on every failure transition', () => {
    for (const status of [
      'stale',
      'mismatch',
      'expired',
      'retryable',
      'error',
    ] as const) {
      expect(reviewFocusTarget(status, 'applying')).toBe('alert');
      expect(reviewFocusTarget(status, 'previewing')).toBe('alert');
    }
  });

  it('moves focus to the status message on apply completion', () => {
    expect(reviewFocusTarget('applied', 'applying')).toBe('applied-status');
  });

  it('moves focus to the in-flight status while previewing and applying', () => {
    // The clicked button disables (preview) or unmounts (apply) on these
    // transitions — without the deliberate move focus would sit on the body
    // for the whole request flight.
    expect(reviewFocusTarget('previewing', 'idle')).toBe('previewing-status');
    expect(reviewFocusTarget('previewing', 'reviewing')).toBe(
      'previewing-status',
    );
    expect(reviewFocusTarget('applying', 'reviewing')).toBe('applying-status');
    expect(reviewFocusTarget('applying', 'expired')).toBe('applying-status');
  });

  it('moves focus to the result heading when a preview completes', () => {
    expect(reviewFocusTarget('reviewing', 'previewing')).toBe('review-heading');
  });

  it('moves focus to the setup heading on a fresh review (→idle unmounts the result)', () => {
    for (const previous of [
      'stale',
      'mismatch',
      'expired',
      'error',
      'applied',
      'retryable',
    ] as const) {
      expect(reviewFocusTarget('idle', previous)).toBe('setup-heading');
    }
    expect(reviewFocusTarget('idle', 'idle')).toBe('none');
  });

  it('leaves focus alone for intra-reviewing transitions', () => {
    expect(reviewFocusTarget('reviewing', 'reviewing')).toBe('none');
  });
});
