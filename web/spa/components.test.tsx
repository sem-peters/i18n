import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import type { Cell, Language, ReviewExportDocument } from './api';
import {
  CellValue,
  ChangeBadge,
  changeCueText,
  ConflictAlert,
  FilterBar,
  formatReviewValue,
  LoginForm,
  MAX_VISIBLE_ROWS,
  REVIEW_MAX_VISIBLE_ROWS,
  REVIEW_ROW_WINDOW_PAGE,
  ReviewDetailRow,
  ReviewExportView,
  ReviewKeyRow,
  ReviewSummaryCounts,
  ROW_PAGE_SIZE,
  StatusMessage,
  TranslationTable,
  WindowedDetailRows,
  WindowedKeyRows,
  paginationWindow,
  rowEditorState,
  type EditorSessionState,
  type TableRow,
} from './components';
import { IDLE, type EditState } from './editing';
import type { DiffDetailWire, DiffReviewKeySummaryWire } from './review';

const languages: Language[] = [
  {
    locale: 'en',
    displayName: 'English',
    custom: false,
    autoTranslationSupported: true,
    position: 0,
    warning: null,
  },
  {
    locale: 'ar',
    displayName: 'Arabic',
    custom: false,
    autoTranslationSupported: true,
    position: 1,
    warning: null,
  },
];

function cell(overrides: Partial<Cell>): Cell {
  return {
    namespaceSlug: 'app',
    translationKey: 'hello.world',
    locale: 'en',
    value: null,
    valueRevision: '0',
    ...overrides,
  };
}

function row(key: string, cells: Record<string, Cell>): TableRow {
  return { key, cells: new Map(Object.entries(cells)) };
}

const noopDispatch = () => undefined;
const freshKey = () => '01ARZ3NDEKTSV4RRFFQ69G5FAV';
const focusFallbackRef = { current: null };

function renderTable(overrides: {
  rows?: TableRow[];
  editState?: EditState;
  sourceLocale?: string | null;
  filterResetKey?: string;
  interactionDisabled?: boolean;
}): string {
  return renderToStaticMarkup(
    <TranslationTable
      rows={overrides.rows ?? []}
      columns={languages}
      caption="Translations"
      editState={overrides.editState ?? IDLE}
      dispatch={noopDispatch}
      freshKey={freshKey}
      sourceLocale={overrides.sourceLocale ?? 'en'}
      filterResetKey={overrides.filterResetKey ?? '||'}
      focusTrackingRef={{ current: null }}
      interactionDisabled={overrides.interactionDisabled ?? false}
      focusFallbackRef={focusFallbackRef}
    />,
  );
}

describe('paginationWindow (R3 perf minor: the cap path is tested directly)', () => {
  it('reports a mid-pagination window with an enabled button', () => {
    const window = paginationWindow(205, ROW_PAGE_SIZE);
    expect(window).toEqual({
      shown: ROW_PAGE_SIZE,
      hidden: 205 - ROW_PAGE_SIZE,
      capped: false,
      showMoreDisabled: false,
    });
  });

  it('reports exhaustion with a disabled button and no cap', () => {
    const window = paginationWindow(205, 205);
    expect(window.hidden).toBe(0);
    expect(window.capped).toBe(false);
    expect(window.showMoreDisabled).toBe(true);
  });

  it('reports the MAX_VISIBLE_ROWS cap with rows still hidden', () => {
    const window = paginationWindow(MAX_VISIBLE_ROWS + 5, MAX_VISIBLE_ROWS);
    expect(window.shown).toBe(MAX_VISIBLE_ROWS);
    expect(window.hidden).toBe(5);
    expect(window.capped).toBe(true);
    expect(window.showMoreDisabled).toBe(true);
  });

  it('does not report the cap once every row is shown', () => {
    const window = paginationWindow(MAX_VISIBLE_ROWS, MAX_VISIBLE_ROWS);
    expect(window.capped).toBe(false);
    expect(window.showMoreDisabled).toBe(true);
  });

  it('clamps the window to the row count for small result sets', () => {
    const window = paginationWindow(3, ROW_PAGE_SIZE);
    expect(window.shown).toBe(3);
    expect(window.hidden).toBe(0);
    expect(window.showMoreDisabled).toBe(true);
  });
});

describe('rowEditorState (R4 item 1: per-row editor gating)', () => {
  const editingState: EditorSessionState = {
    status: 'editing',
    key: 'a.key',
    locale: 'en',
    baseVersion: 1,
    draft: 'x',
    errorMessage: null,
  };

  it('returns the state only for the row containing the active cell', () => {
    expect(rowEditorState(editingState, 'a.key/en', 'a.key', languages)).toBe(
      editingState,
    );
    expect(
      rowEditorState(editingState, 'a.key/en', 'b.key', languages),
    ).toBeNull();
  });

  it('returns null when no editor state exists or no cell is active', () => {
    expect(rowEditorState(null, 'a.key/en', 'a.key', languages)).toBeNull();
    expect(rowEditorState(editingState, null, 'a.key', languages)).toBeNull();
  });

  it('matches only cells in the visible columns', () => {
    // 'de' is not among the test columns, so no row contains that cell.
    expect(
      rowEditorState(editingState, 'a.key/de', 'a.key', languages),
    ).toBeNull();
  });

  it('passes a saving-state object through for the active row only', () => {
    const savingState: EditorSessionState = {
      status: 'saving',
      key: 'a.key',
      locale: 'en',
      draft: 'x',
      baseVersion: 1,
      idempotencyKey: '01ARZ3NDEKTSV4RRFFQ69G5FAV',
    };
    expect(rowEditorState(savingState, 'a.key/en', 'a.key', languages)).toBe(
      savingState,
    );
    expect(
      rowEditorState(savingState, 'a.key/en', 'b.key', languages),
    ).toBeNull();
  });
});

describe('CellValue missing/empty indicators (DOM-009, WCAG 1.4.1)', () => {
  it('renders missing cells with an explicit text indicator', () => {
    const html = renderToStaticMarkup(
      <CellValue cell={cell({ value: null, valueRevision: '0' })} />,
    );
    expect(html).toContain('Missing');
    expect(html).toContain('cell-missing');
  });

  it('renders present-empty cells with a distinct text indicator', () => {
    const html = renderToStaticMarkup(
      <CellValue cell={cell({ value: '', valueRevision: '1' })} />,
    );
    expect(html).toContain('Empty');
    expect(html).toContain('cell-empty');
    expect(html).not.toContain('Missing');
  });

  it('renders present values with dir="auto" for Unicode/RTL content', () => {
    const html = renderToStaticMarkup(
      <CellValue cell={cell({ value: 'مرحبا', valueRevision: '2' })} />,
    );
    expect(html).toContain('dir="auto"');
    expect(html).toContain('مرحبا');
  });
});

describe('StatusMessage live region', () => {
  it('renders a polite status role', () => {
    const html = renderToStaticMarkup(<StatusMessage message="Saved." />);
    expect(html).toContain('role="status"');
    expect(html).toContain('Saved.');
  });
});

describe('ConflictAlert accessibility (CLT-006, WCAG 2.2 AA)', () => {
  it('renders an assertive alert labelled by its heading with text meaning', () => {
    const html = renderToStaticMarkup(
      <ConflictAlert
        title="Conflict"
        message="The value changed on the server."
        detail="Current server value: Bonjour"
        actions={[{ label: 'Reload latest', onSelect: () => undefined }]}
        onCancel={() => undefined}
      />,
    );
    expect(html).toContain('role="alert"');
    expect(html).toContain('tabindex="-1"');
    expect(html).toContain('aria-labelledby');
    expect(html).toContain('Conflict');
    expect(html).toContain('The value changed on the server.');
    expect(html).toContain('Current server value: Bonjour');
    expect(html).toContain('Reload latest');
    expect(html).toContain('Cancel');
    // The warning glyph is decorative, never the sole indicator.
    expect(html).toContain('aria-hidden="true"');
  });
});

describe('LoginForm', () => {
  it('labels both inputs and marks the error as an assertive alert', () => {
    const html = renderToStaticMarkup(
      <LoginForm
        onLogin={() => Promise.resolve()}
        errorMessage="Invalid credentials"
        busy={false}
      />,
    );
    expect(html).toContain('Sign in');
    expect(html).toContain('type="email"');
    expect(html).toContain('type="password"');
    expect(html).toContain('role="alert"');
    expect(html).toContain('Invalid credentials');
    // MAJOR-4: the error is focusable so a failed sign-in never drops focus.
    expect(html).toContain('tabindex="-1"');
  });

  it('disables the submit button while busy', () => {
    const html = renderToStaticMarkup(
      <LoginForm
        onLogin={() => Promise.resolve()}
        errorMessage={null}
        busy={true}
      />,
    );
    expect(html).toContain('disabled=""');
    expect(html).toContain('Signing in…');
  });
});

describe('FilterBar (DOM-012)', () => {
  it('labels every filter control', () => {
    const html = renderToStaticMarkup(
      <FilterBar
        languages={languages}
        values={{ locale: '', valueState: '', keyPrefix: '' }}
        onChange={() => undefined}
        onApply={() => undefined}
      />,
    );
    expect(html).toContain('aria-label="Translation filters"');
    expect(html).toContain('Locale');
    expect(html).toContain('Value state');
    expect(html).toContain('Key prefix');
    expect(html).toContain('Apply filters');
    expect(html).toContain('Missing');
    expect(html).toContain('Empty');
    expect(html).toContain('Non-empty');
  });

  it('R2 FIX-3: locks every control with an explicit explanation while an edit is active', () => {
    const html = renderToStaticMarkup(
      <FilterBar
        languages={languages}
        values={{ locale: '', valueState: '', keyPrefix: '' }}
        onChange={() => undefined}
        onApply={() => undefined}
        disabled={true}
      />,
    );
    // Every control is disabled so a filter change cannot orphan an active
    // edit session and silently lose the draft.
    const controls = html.match(/<(select|input|button)[^>]*>/g) ?? [];
    expect(controls.length).toBeGreaterThan(0);
    for (const control of controls) {
      expect(control).toContain('disabled');
    }
    expect(html).toContain('filter-disabled-note');
    expect(html).toContain('role="status"');
    expect(html).toContain('Filters are paused while an edit is in progress');
  });
});

describe('TranslationTable structure', () => {
  it('uses native table semantics with caption and scoped headers', () => {
    const html = renderTable({
      rows: [
        row('hello.world', {
          en: cell({ value: 'Hello', valueRevision: '1' }),
          ar: cell({ locale: 'ar', value: null, valueRevision: '0' }),
        }),
      ],
    });
    expect(html).toContain('<table');
    expect(html).toContain('<caption>Translations</caption>');
    expect(html).toContain('scope="col"');
    expect(html).toContain('scope="row"');
    expect(html).toContain('hello.world');
  });

  it('gives every Edit button an accessible name naming key and locale', () => {
    const html = renderTable({
      rows: [
        row('hello.world', {
          en: cell({ value: 'Hello', valueRevision: '1' }),
        }),
      ],
    });
    expect(html).toContain('aria-label="Edit hello.world (en)"');
  });

  describe('MAJOR-5: filtered cells and the source column', () => {
    it('renders non-matching cells as a muted placeholder with NO Edit button', () => {
      const html = renderTable({
        rows: [row('hello.world', {})],
      });
      expect(html).toContain('cell-filtered');
      expect(html).toContain('Filtered out');
      expect(html).not.toContain('aria-label="Edit');
    });

    it('labels the source-locale column "(source)"', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
          }),
        ],
        sourceLocale: 'en',
      });
      expect(html).toContain('en (source)');
      // The non-source column carries no such label.
      expect(html).not.toContain('ar (source)');
    });
  });

  describe('MAJOR-1: edit buttons during an active session', () => {
    const editingState: EditState = {
      status: 'editing',
      key: 'hello.world',
      locale: 'en',
      baseVersion: 1,
      draft: 'Hello',
      errorMessage: null,
    };

    it('disables every other cell Edit button while a session is active', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
            ar: cell({ locale: 'ar', value: 'مرحبا', valueRevision: '1' }),
          }),
          row('other.key', {
            en: cell({
              translationKey: 'other.key',
              value: 'Other',
              valueRevision: '1',
            }),
          }),
        ],
        editState: editingState,
      });
      // The active cell renders the editor, not an Edit button; every other
      // Edit button is disabled so a second edit cannot interrupt a save.
      const editButtons =
        html.match(/<button[^>]*aria-label="Edit [^"]*"[^>]*>/g) ?? [];
      expect(editButtons.length).toBeGreaterThan(0);
      for (const button of editButtons) {
        expect(button).toContain('disabled');
      }
    });

    it('renders the inline editor for the active cell with a labelled input', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
          }),
        ],
        editState: editingState,
      });
      expect(html).toContain('cell-editor');
      expect(html).toContain('Value for hello.world (en)');
      // Minors: dir="auto" on the editor input.
      expect(html).toContain('dir="auto"');
      expect(html).toContain('Save');
      expect(html).toContain('Cancel');
    });
  });

  describe('MAJOR-6 / R2: row pagination', () => {
    const manyRows = (count: number): TableRow[] => {
      const rows: TableRow[] = [];
      for (let index = 0; index < count; index += 1) {
        rows.push(
          row(`key.${String(index).padStart(4, '0')}`, {
            en: cell({
              translationKey: `key.${String(index).padStart(4, '0')}`,
              value: 'v',
              valueRevision: '1',
            }),
          }),
        );
      }
      return rows;
    };

    it('renders at most ROW_PAGE_SIZE rows and offers a show-more control', () => {
      const rows = manyRows(ROW_PAGE_SIZE + 5);
      const html = renderTable({ rows });
      const renderedRows = html.match(/scope="row"/g) ?? [];
      expect(renderedRows).toHaveLength(ROW_PAGE_SIZE);
      expect(html).toContain('row-page-status');
      expect(html).toContain(`Showing ${ROW_PAGE_SIZE} of ${rows.length} keys`);
      expect(html).toContain('Show more rows');
    });

    it('keeps the button OUTSIDE the live region (R2 coherence minor)', () => {
      const html = renderTable({ rows: manyRows(ROW_PAGE_SIZE + 5) });
      // The status paragraph carries role="status"; the button is a sibling,
      // never a descendant of the live region.
      const statusMatch = html.match(/<p role="status"[^>]*>([\s\S]*?)<\/p>/);
      expect(statusMatch).not.toBeNull();
      expect(statusMatch?.[1]).not.toContain('<button');
      expect(html).toContain('tabindex="-1"');
    });

    it('renders every row and no pagination region when the set fits one page', () => {
      const html = renderTable({
        rows: [
          row('a', { en: cell({ translationKey: 'a', value: 'v' }) }),
          row('b', { en: cell({ translationKey: 'b', value: 'v' }) }),
        ],
      });
      const renderedRows = html.match(/scope="row"/g) ?? [];
      expect(renderedRows).toHaveLength(2);
      expect(html).not.toContain('Show more rows');
      expect(html).not.toContain('row-page-status');
    });

    it('marks the key column cells for pinning (R3: row identity is pinned)', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
            ar: cell({ locale: 'ar', value: 'مرحبا', valueRevision: '1' }),
          }),
        ],
        sourceLocale: 'en',
      });
      // The corner header and the row header carry the sticky key-column
      // class; locale cells do not.
      const keyCells = html.match(/class="column-key"/g) ?? [];
      expect(keyCells.length).toBeGreaterThanOrEqual(2);
    });

    it('R3 FIX-2: locks Edit buttons while a stale-grid flight is in progress', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
          }),
        ],
        interactionDisabled: true,
      });
      const editButtons =
        html.match(/<button[^>]*aria-label="Edit [^"]*"[^>]*>/g) ?? [];
      expect(editButtons.length).toBeGreaterThan(0);
      for (const button of editButtons) {
        expect(button).toContain('disabled');
      }
    });
  });

  describe('R2 FIX-6: saving editor state', () => {
    it('renders a focusable saving status while the input is disabled', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
          }),
        ],
        editState: {
          status: 'saving',
          key: 'hello.world',
          locale: 'en',
          draft: 'Hello',
          baseVersion: 1,
          idempotencyKey: '01ARZ3NDEKTSV4RRFFQ69G5FAV',
        },
      });
      expect(html).toContain('editor-saving');
      expect(html).toContain('role="status"');
      expect(html).toContain('tabindex="-1"');
      expect(html).toContain('Saving Value for hello.world (en)');
      // The input is disabled during the write.
      expect(html).toContain('disabled=""');
    });
  });

  describe('retryable editor state', () => {
    it('explains identical-request retry semantics in text', () => {
      const html = renderTable({
        rows: [
          row('hello.world', {
            en: cell({ value: 'Hello', valueRevision: '1' }),
          }),
        ],
        editState: {
          status: 'retryable',
          key: 'hello.world',
          locale: 'en',
          draft: 'Hello',
          baseVersion: 1,
          idempotencyKey: '01ARZ3NDEKTSV4RRFFQ69G5FAV',
          message: 'Network failure',
        },
      });
      expect(html).toContain('role="alert"');
      expect(html).toContain('Retry resends the identical request.');
      expect(html).toContain('Retry');
    });
  });
});

describe('P4-008 review non-color cues (CLT-006)', () => {
  it('ChangeBadge carries the change meaning as visible text, never color-only', () => {
    for (const [changeType, cue] of [
      ['creation', '+ creation'],
      ['deletion', '− deletion'],
      ['modification', '~ modification'],
      ['unchanged', '= unchanged'],
    ] as const) {
      const markup = renderToStaticMarkup(
        <ChangeBadge changeType={changeType} />,
      );
      expect(markup).toContain(cue);
      expect(markup).toContain(`change-${changeType}`);
    }
  });

  it('changeCueText labels every registered change type', () => {
    expect(changeCueText('creation')).toBe('+ creation');
    expect(changeCueText('deletion')).toBe('− deletion');
    expect(changeCueText('modification')).toBe('~ modification');
    expect(changeCueText('unchanged')).toBe('= unchanged');
  });

  it('ReviewSummaryCounts renders every count as labeled text', () => {
    const markup = renderToStaticMarkup(
      <ReviewSummaryCounts
        summary={{ creations: 3, deletions: 1, modifications: 2, unchanged: 5 }}
      />,
    );
    expect(markup).toContain('+ creation');
    expect(markup).toContain('− deletion');
    expect(markup).toContain('~ modification');
    expect(markup).toContain('= unchanged');
    expect(markup).toContain('3');
    expect(markup).toContain('1');
    expect(markup).toContain('2');
    expect(markup).toContain('5');
  });
});

// ---------------------------------------------------------------------------
// P4-008 fix round (F-3/F-5): the review workspace's bounded, memoized row
// rendering and the inspectable full-export view.
// ---------------------------------------------------------------------------

function reviewDetail(
  key: string,
  locales: string[],
  namespaceSlug = 'app',
): DiffDetailWire {
  return {
    namespaceSlug,
    translationKey: key,
    changeType: 'modification',
    values: locales.map((locale) => ({
      locale,
      changeType: 'modification' as const,
      sourceValue: `source-${locale}`,
      targetValue: `target-${locale}`,
      sourceValueRevision: '1',
      targetValueRevision: '1',
    })),
  };
}

function reviewKeySummary(
  key: string,
  namespaceSlug = 'app',
): DiffReviewKeySummaryWire {
  return {
    namespaceSlug,
    translationKey: key,
    changeType: 'creation',
    createdValues: 2,
    modifiedValues: 1,
    deletedValues: 0,
    missingValues: 1,
    unchangedValues: 3,
  };
}

function countOccurrences(haystack: string, needle: string): number {
  return haystack.split(needle).length - 1;
}

describe('formatReviewValue (DOM-009 text cues)', () => {
  it('keeps missing, present-empty, and present values distinct as text', () => {
    expect(formatReviewValue(null)).toBe('Missing');
    expect(formatReviewValue('')).toBe('Empty ("")');
    expect(formatReviewValue('hello')).toBe('hello');
  });
});

describe('paginationWindow with an explicit cap (F-5 review window)', () => {
  it('reports the review cap with rows still hidden', () => {
    const window = paginationWindow(
      REVIEW_MAX_VISIBLE_ROWS + 50,
      REVIEW_MAX_VISIBLE_ROWS,
      REVIEW_MAX_VISIBLE_ROWS,
    );
    expect(window.shown).toBe(REVIEW_MAX_VISIBLE_ROWS);
    expect(window.hidden).toBe(50);
    expect(window.capped).toBe(true);
    expect(window.showMoreDisabled).toBe(true);
  });

  it('never shows more than the cap, however large the visible count', () => {
    const window = paginationWindow(
      REVIEW_MAX_VISIBLE_ROWS + 50,
      REVIEW_MAX_VISIBLE_ROWS + 500,
      REVIEW_MAX_VISIBLE_ROWS,
    );
    expect(window.shown).toBeLessThanOrEqual(REVIEW_MAX_VISIBLE_ROWS);
  });
});

describe('ReviewDetailRow / ReviewKeyRow (F-5 memoized rows)', () => {
  it('renders the change badge, the namespace/key identity, and every locale cell as text', () => {
    const html = renderToStaticMarkup(
      <ReviewDetailRow detail={reviewDetail('greeting', ['en', 'de'])} />,
    );
    expect(html).toContain('~ modification');
    expect(html).toContain('app / greeting');
    expect(html).toContain('source-en');
    expect(html).toContain('target-en');
    expect(html).toContain('source-de');
    expect(html).toContain('dir="auto"');
  });

  it('renders missing and present-empty cells with distinct text indicators', () => {
    const detail = reviewDetail('greeting', ['en']);
    const value = detail.values[0];
    if (value !== undefined) {
      value.sourceValue = null;
      value.targetValue = '';
    }
    const html = renderToStaticMarkup(<ReviewDetailRow detail={detail} />);
    expect(html).toContain('Missing');
    expect(html).toContain('Empty (&quot;&quot;)');
  });

  it('renders one key summary with all five counts as labeled text', () => {
    const html = renderToStaticMarkup(
      <ReviewKeyRow keySummary={reviewKeySummary('greeting')} />,
    );
    expect(html).toContain('+ creation');
    expect(html).toContain('app / greeting');
    expect(html).toContain('created 2');
    expect(html).toContain('modified 1');
    expect(html).toContain('deleted 0');
    expect(html).toContain('missing 1');
    expect(html).toContain('unchanged 3');
  });

  it('pins the memoization structurally (keystrokes must not re-render rows)', () => {
    // F-5: every row and window component is a React.memo component whose
    // props are immutable identities (mergeDetailPage shares untouched
    // entries), so an unrelated page re-render bails out of the row list.
    for (const component of [
      ReviewDetailRow,
      ReviewKeyRow,
      WindowedDetailRows,
      WindowedKeyRows,
    ]) {
      expect((component as { $$typeof: symbol }).$$typeof).toBe(
        Symbol.for('react.memo'),
      );
    }
  });
});

describe('WindowedDetailRows (F-5 bounded rendered rows)', () => {
  it('renders at most the initial window of a many-row list with a show-more control', () => {
    // F-5 proof: 250 accumulated rows render only REVIEW_ROW_WINDOW_PAGE —
    // the rendered count is bounded no matter how much data accumulated.
    const details = Array.from({ length: 250 }, (_, index) =>
      reviewDetail(`key-${String(index).padStart(3, '0')}`, ['en']),
    );
    const html = renderToStaticMarkup(
      <WindowedDetailRows
        details={details}
        emptyMessage="No value-level changes in the loaded pages."
        rowNoun="detail rows"
      />,
    );
    expect(countOccurrences(html, 'class="review-detail-row"')).toBe(
      REVIEW_ROW_WINDOW_PAGE,
    );
    expect(html).toContain(
      `Showing ${REVIEW_ROW_WINDOW_PAGE} of 250 detail rows`,
    );
    expect(html).toContain('Show more detail rows');
    expect(html).not.toContain('key-249');
  });

  it('renders every row and no show-more control when the list fits the window', () => {
    const html = renderToStaticMarkup(
      <WindowedDetailRows
        details={[reviewDetail('a', ['en']), reviewDetail('b', ['de'])]}
        emptyMessage="empty"
        rowNoun="detail rows"
      />,
    );
    expect(countOccurrences(html, 'class="review-detail-row"')).toBe(2);
    expect(html).toContain('Showing 2 of 2 detail rows');
    expect(html).not.toContain('Show more');
  });

  it('renders the empty message when no rows are loaded', () => {
    const html = renderToStaticMarkup(
      <WindowedDetailRows
        details={[]}
        emptyMessage="No value-level changes in the loaded pages."
        rowNoun="detail rows"
      />,
    );
    expect(html).toContain('No value-level changes in the loaded pages.');
    expect(html).not.toContain('review-detail-row');
  });
});

describe('WindowedKeyRows (F-5 bounded rendered rows)', () => {
  it('renders at most the initial window of a many-row key list', () => {
    const keys = Array.from({ length: 120 }, (_, index) =>
      reviewKeySummary(`key-${String(index).padStart(3, '0')}`),
    );
    const html = renderToStaticMarkup(
      <WindowedKeyRows
        keys={keys}
        emptyMessage="No key summaries loaded yet."
        rowNoun="key rows"
      />,
    );
    expect(countOccurrences(html, 'class="review-key-row"')).toBe(
      REVIEW_ROW_WINDOW_PAGE,
    );
    expect(html).toContain(`Showing ${REVIEW_ROW_WINDOW_PAGE} of 120 key rows`);
    expect(html).toContain('Show more key rows');
  });
});

describe('ReviewExportView (F-3 inspectable full-export content)', () => {
  const exportDocument: ReviewExportDocument = {
    application: 'acme',
    source: 'dev',
    target: 'prod',
    locales: ['en', 'de'],
    namespaces: ['app'],
    summary: { creations: 1, deletions: 0, modifications: 1, unchanged: 0 },
    details: [reviewDetail('greeting', ['en', 'de'])],
    keys: [reviewKeySummary('greeting')],
    changeSetHash: 'sha256:abc',
    sourceContentRevision: '1',
    targetContentRevision: '2',
    structureRevision: '3',
  };

  it('renders the ACTUAL export content — rows and values, not just counts', () => {
    // F-3 mutation-check target: an export view rendering only the counts
    // line (the pre-fix behavior) fails these assertions.
    const html = renderToStaticMarkup(
      <ReviewExportView document={exportDocument} />,
    );
    expect(html).toContain('Full diff export');
    expect(html).toContain('Export of dev → prod');
    expect(html).toContain('locales en, de');
    // The exported detail row with its per-locale values.
    expect(html).toContain('Exported value details');
    expect(html).toContain('app / greeting');
    expect(html).toContain('source-en');
    expect(html).toContain('target-de');
    // The exported key summary with its counts.
    expect(html).toContain('Exported key summaries');
    expect(html).toContain('created 2');
  });

  it('renders explicit empty messages for an empty export (content assertions have teeth)', () => {
    const html = renderToStaticMarkup(
      <ReviewExportView
        document={{ ...exportDocument, details: [], keys: [] }}
      />,
    );
    expect(html).toContain('The export contains no value-level changes.');
    expect(html).toContain('The export contains no key summaries.');
    expect(html).not.toContain('app / greeting');
  });
});
