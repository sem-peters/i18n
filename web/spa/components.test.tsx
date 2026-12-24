import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import type { Cell, Language } from './api';
import {
  CellValue,
  ChangeBadge,
  changeCueText,
  ConflictAlert,
  FilterBar,
  LoginForm,
  MAX_VISIBLE_ROWS,
  ReviewSummaryCounts,
  ROW_PAGE_SIZE,
  StatusMessage,
  TranslationTable,
  paginationWindow,
  rowEditorState,
  type EditorSessionState,
  type TableRow,
} from './components';
import { IDLE, type EditState } from './editing';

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
