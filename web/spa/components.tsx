// Presentational components for the SPA translation slice (P2-010,
// requirements CLT-003, CLT-006, API-008). These components are deliberately
// prop-driven so their accessibility semantics (WCAG 2.2 AA) are verifiable
// with static markup tests; the interactive behavior is verified end to end
// by the SPA driver suites.
//
// Review dispositions (ADR-0041):
//   - Round 1: edit-session guards, replayed-failure decoding, filtered-cell
//     placeholders, row pagination, editor-local draft.
//   - Round 2: pagination focus handoff, filter-identity page reset, filter
//     lock during edit, saving-status focus target, never-steal guards.
//   - Round 3 (this file's focus scope): the general focus rescue is HOISTED
//     to TranslationsPage (R3 FIX-1) so it survives the whole table
//     unmounting; this component keeps only the session-end focus return,
//     whose guard is element-state based (R3 FIX-3): focus returns only when
//     it was lost to the body because the focused element was removed or
//     disabled by the re-render — a connected, enabled, deliberately focused
//     element is never stolen from, inside or outside the grid.
//   - Memoization (R3 FIX-4; R4 item 1 — the claim is now true by
//     construction): keystrokes never re-render the grid (editor-local
//     draft). Save-state transitions (editing↔saving↔retryable) re-render
//     only the active row, because the editor state is gated PER ROW
//     (rowEditorState) — unrelated rows keep identical props. Session
//     start/end transitions (begin, cancel, save outcome) re-render every
//     visible row because each Edit button's disabled state must flip
//     (round-1 MAJOR-1) — bounded by the visible window (≤ MAX_VISIBLE_ROWS).
//   - The pinned column is the KEY column (row identity, R3 ux minor); the
//     source column keeps its "(source)" label and its guaranteed presence
//     in the column set.

import {
  memo,
  useCallback,
  useEffect,
  useId,
  useRef,
  useState,
  type RefObject,
} from 'react';
import type { Cell, Language, ReviewExportDocument } from './api';
import type { EditAction, EditState } from './editing';
import {
  detailKey,
  type ChangeType,
  type DiffDetailWire,
  type DiffReviewKeySummaryWire,
  type DiffSummaryWire,
} from './review';

/**
 * CellValue renders one translation cell value. Missing (value null) and
 * present-empty (value "") are distinct states (DOM-009) and each carries an
 * explicit TEXT indicator — never a color-only cue (WCAG 2.2 AA 1.4.1).
 * Present values render with dir="auto" so Unicode and RTL content display
 * correctly (CLT-006).
 */
export function CellValue({ cell }: { cell: Cell }) {
  if (cell.value === null) {
    return <span className="cell-indicator cell-missing">Missing</span>;
  }
  if (cell.value === '') {
    return <span className="cell-indicator cell-empty">Empty</span>;
  }
  return (
    <span className="cell-value" dir="auto">
      {cell.value}
    </span>
  );
}

/** StatusMessage is a polite live region for save outcome notices. */
export function StatusMessage({ message }: { message: string }) {
  return (
    <p role="status" className="status-message">
      {message}
    </p>
  );
}

// ---------------------------------------------------------------------------
// P4-008 review workspace presentational bits (CLT-006 non-color cues)
// ---------------------------------------------------------------------------

/** changeCueText is the TEXT cue of one change type — the meaning is carried
 *  by the words and the sign glyph, never by color alone (WCAG 2.2 AA
 *  1.4.1). The glyph is decorative-constant per type; the word is the cue. */
export function changeCueText(changeType: ChangeType): string {
  switch (changeType) {
    case 'creation':
      return '+ creation';
    case 'deletion':
      return '− deletion';
    case 'modification':
      return '~ modification';
    case 'unchanged':
      return '= unchanged';
  }
}

/**
 * ChangeBadge renders one change type as a text badge (CLT-006): the cue is
 * the visible TEXT ("+ creation" etc.), so the review flow never depends on
 * color perception. Exported for static-markup tests.
 */
export function ChangeBadge({ changeType }: { changeType: ChangeType }) {
  return (
    <span className={`change-badge change-${changeType}`}>
      {changeCueText(changeType)}
    </span>
  );
}

/**
 * ReviewSummaryCounts renders the diff summary counts as a labeled text
 * list (CLT-006): every count is announced as "N creations" etc. — no
 * color-only or position-only encoding.
 */
export function ReviewSummaryCounts({ summary }: { summary: DiffSummaryWire }) {
  return (
    <ul className="review-summary-counts">
      <li>
        <ChangeBadge changeType="creation" />: {summary.creations}
      </li>
      <li>
        <ChangeBadge changeType="deletion" />: {summary.deletions}
      </li>
      <li>
        <ChangeBadge changeType="modification" />: {summary.modifications}
      </li>
      <li>
        <ChangeBadge changeType="unchanged" />: {summary.unchanged}
      </li>
    </ul>
  );
}

export interface ConflictAction {
  label: string;
  onSelect: () => void;
}

interface ConflictAlertProps {
  title: string;
  message: string;
  /** detail carries supporting text such as the current server value. */
  detail?: string;
  actions: ConflictAction[];
  onCancel: () => void;
}

/**
 * ConflictAlert renders an accessible conflict/expired notice (CLT-006,
 * WCAG 2.2 AA): role="alert" announces it assertively to screen readers,
 * tabIndex=-1 plus focus-on-mount moves keyboard and screen-reader users to
 * it (deliberate and documented: an assertive notification takes focus even
 * if the reader moved elsewhere — see ADR-0041 known limitations), the
 * heading and message carry the meaning as text (the warning glyph is
 * aria-hidden — never the sole indicator), and every resolution is a
 * natively keyboard-operable button with a visible focus indicator. The
 * title is an h2 so the page heading order (h1 → h2) is preserved.
 */
export function ConflictAlert({
  title,
  message,
  detail,
  actions,
  onCancel,
}: ConflictAlertProps) {
  const titleId = useId();
  const alertRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    alertRef.current?.focus();
  }, []);

  return (
    <div
      role="alert"
      tabIndex={-1}
      ref={alertRef}
      className="conflict-alert"
      aria-labelledby={titleId}
    >
      <h2 id={titleId} className="conflict-title">
        <span aria-hidden="true" className="conflict-icon">
          ⚠
        </span>{' '}
        {title}
      </h2>
      <p>{message}</p>
      {detail !== undefined && detail !== '' ? <p>{detail}</p> : null}
      <div className="conflict-actions">
        {actions.map((action) => (
          <button key={action.label} type="button" onClick={action.onSelect}>
            {action.label}
          </button>
        ))}
        <button type="button" onClick={onCancel}>
          Cancel
        </button>
      </div>
    </div>
  );
}

interface LoginFormProps {
  onLogin: (email: string, password: string) => Promise<void>;
  errorMessage: string | null;
  busy: boolean;
}

/** LoginForm is the SPA local-login variant (POST /v1/auth/login). */
export function LoginForm({ onLogin, errorMessage, busy }: LoginFormProps) {
  const emailId = useId();
  const passwordId = useId();
  const errorRef = useRef<HTMLParagraphElement>(null);
  const previousError = useRef(errorMessage);

  // MAJOR-4: a failed sign-in moves focus to the error message (which is
  // also an assertive live region) instead of dropping it to the body.
  useEffect(() => {
    if (errorMessage !== null && previousError.current !== errorMessage) {
      errorRef.current?.focus();
    }
    previousError.current = errorMessage;
  }, [errorMessage]);

  return (
    <section aria-labelledby="login-heading" className="login-form">
      <h2 id="login-heading">Sign in</h2>
      <form
        onSubmit={(event) => {
          event.preventDefault();
          const data = new FormData(event.currentTarget);
          const email = String(data.get('email') ?? '');
          const password = String(data.get('password') ?? '');
          void onLogin(email, password);
        }}
      >
        <p>
          <label htmlFor={emailId}>Email</label>{' '}
          <input
            id={emailId}
            name="email"
            type="email"
            autoComplete="username"
            required
          />
        </p>
        <p>
          <label htmlFor={passwordId}>Password</label>{' '}
          <input
            id={passwordId}
            name="password"
            type="password"
            autoComplete="current-password"
            required
          />
        </p>
        {errorMessage !== null ? (
          <p role="alert" tabIndex={-1} ref={errorRef} className="form-error">
            {errorMessage}
          </p>
        ) : null}
        <p>
          <button type="submit" disabled={busy}>
            {busy ? 'Signing in…' : 'Sign in'}
          </button>
        </p>
      </form>
    </section>
  );
}

export interface FilterValues {
  locale: string;
  valueState: '' | 'missing' | 'empty' | 'nonempty';
  keyPrefix: string;
}

interface FilterBarProps {
  languages: Language[];
  values: FilterValues;
  onChange: (values: FilterValues) => void;
  onApply: () => void;
  /**
   * disabled locks the whole bar while an edit session is active (R2 FIX-3):
   * applying a filter mid-edit could unmount the edited row and orphan the
   * session with a silent draft loss, so filters pause until the edit is
   * saved or cancelled — with an explicit explanation, never a silent loss.
   */
  disabled?: boolean;
}

/**
 * FilterBar renders the structured translation-grid filters (DOM-012):
 * locale (column focus), value state (missing/empty/nonempty), and key
 * prefix. Every control carries an explicit label; the apply button is a
 * native button.
 */
export function FilterBar({
  languages,
  values,
  onChange,
  onApply,
  disabled = false,
}: FilterBarProps) {
  const localeId = useId();
  const stateId = useId();
  const prefixId = useId();

  return (
    <form
      aria-label="Translation filters"
      className="filter-bar"
      onSubmit={(event) => {
        event.preventDefault();
        if (!disabled) {
          onApply();
        }
      }}
    >
      <p>
        <label htmlFor={localeId}>Locale</label>{' '}
        <select
          id={localeId}
          value={values.locale}
          disabled={disabled}
          onChange={(event) =>
            onChange({ ...values, locale: event.target.value })
          }
        >
          <option value="">All locales</option>
          {languages.map((language) => (
            <option key={language.locale} value={language.locale}>
              {language.locale}
            </option>
          ))}
        </select>
      </p>
      <p>
        <label htmlFor={stateId}>Value state</label>{' '}
        <select
          id={stateId}
          value={values.valueState}
          disabled={disabled}
          onChange={(event) =>
            onChange({
              ...values,
              valueState: event.target.value as FilterValues['valueState'],
            })
          }
        >
          <option value="">All states</option>
          <option value="missing">Missing</option>
          <option value="empty">Empty</option>
          <option value="nonempty">Non-empty</option>
        </select>
      </p>
      <p>
        <label htmlFor={prefixId}>Key prefix</label>{' '}
        <input
          id={prefixId}
          type="text"
          value={values.keyPrefix}
          disabled={disabled}
          onChange={(event) =>
            onChange({ ...values, keyPrefix: event.target.value })
          }
        />
      </p>
      <p>
        <button type="submit" disabled={disabled}>
          Apply filters
        </button>
      </p>
      {disabled ? (
        <p role="status" className="filter-disabled-note">
          Filters are paused while an edit is in progress. Save or cancel the
          current edit to change filters.
        </p>
      ) : null}
    </form>
  );
}

/** TableRow is one pivoted translation-key row of the grid. */
export interface TableRow {
  key: string;
  cells: ReadonlyMap<string, Cell>;
}

/** EditorSessionState is the edit state while an editor is rendered. */
export type EditorSessionState = Exclude<
  EditState,
  { status: 'idle' | 'conflict' | 'expired' }
>;

/** ROW_PAGE_SIZE bounds the rendered rows of one grid page (MAJOR-6). */
export const ROW_PAGE_SIZE = 100;

/**
 * MAX_VISIBLE_ROWS caps the rendered window (R2 perf minor): Show more grows
 * the window one page per deliberate click, up to ten pages; beyond the cap
 * the status text directs the reader to narrow the filters.
 */
export const MAX_VISIBLE_ROWS = 1000;

/** PaginationWindow is the derived row-window state for the grid pager. */
export interface PaginationWindow {
  /** shown is the number of rows rendered in the current window. */
  shown: number;
  /** hidden is the number of rows not yet revealed. */
  hidden: number;
  /** capped reports the row cap being reached with rows hidden. */
  capped: boolean;
  /** showMoreDisabled reports the Show more button's disabled state. */
  showMoreDisabled: boolean;
}

/**
 * paginationWindow derives the row-window state (exported for unit tests —
 * R3 perf minor: the cap path is tested directly). The cap and the exhaustion
 * share the disabled-button code path, which the browser suites exercise
 * end to end for exhaustion. `cap` defaults to the grid's MAX_VISIBLE_ROWS;
 * the review workspace passes its own REVIEW_MAX_VISIBLE_ROWS (F-5).
 */
export function paginationWindow(
  rowCount: number,
  visibleCount: number,
  cap: number = MAX_VISIBLE_ROWS,
): PaginationWindow {
  // The cap bounds the RENDERED window at the function level (F-5), not
  // just by call-site discipline: shown never exceeds cap, rowCount, or a
  // negative visible count.
  const shown = Math.min(Math.max(visibleCount, 0), rowCount, cap);
  const hidden = rowCount - shown;
  const capped = shown >= cap && hidden > 0;
  return {
    shown,
    hidden,
    capped,
    showMoreDisabled: hidden === 0 || capped,
  };
}

/**
 * rowEditorState returns the editor state for ONE row: non-null only for the
 * row containing the active cell (R4 item 1). Gating the prop per row is what
 * makes the memoization claim true by construction — across save-state
 * transitions (editing↔saving↔retryable) unrelated memoized rows keep
 * identical props and never re-render; only the active row's editorState
 * identity changes. Exported for unit tests.
 */
export function rowEditorState(
  editorState: EditorSessionState | null,
  activeCellId: string | null,
  rowKey: string,
  columns: Language[],
): EditorSessionState | null {
  if (editorState === null || activeCellId === null) {
    return null;
  }
  return columns.some(
    (language) => `${rowKey}/${language.locale}` === activeCellId,
  )
    ? editorState
    : null;
}

interface TranslationTableProps {
  rows: TableRow[];
  columns: Language[];
  caption: string;
  editState: EditState;
  dispatch: (action: EditAction) => void;
  /** freshKey returns a new ULID for save actions (injected clock). */
  freshKey: () => string;
  /** sourceLocale labels the source-locale column "(source)" (MAJOR-5). */
  sourceLocale: string | null;
  /**
   * filterResetKey identifies the applied filter set: the row page resets
   * when it changes and is PRESERVED across reloads that keep the same
   * filters (R2 FIX-2).
   */
  filterResetKey: string;
  /**
   * focusTrackingRef is the page-owned ref of the element that most recently
   * held focus inside the grid region (R3 FIX-1: tracking and the general
   * rescue live at the page level so they survive this table unmounting).
   * The session-end return reads it to tell a re-render focus loss apart
   * from a deliberate click-away.
   */
  focusTrackingRef: RefObject<HTMLElement | null>;
  /**
   * interactionDisabled locks the Edit buttons while a filter reload is in
   * flight over stale data (R3 FIX-2): beginning an edit on a row the
   * incoming filter excludes would orphan the session when the reload lands.
   */
  interactionDisabled: boolean;
  /**
   * focusFallbackRef receives focus when the session ends but the edited
   * cell's Edit button no longer renders.
   */
  focusFallbackRef: RefObject<HTMLElement | null>;
}

/**
 * TranslationTable renders the pivoted translation grid with inline editing.
 * The table uses native semantics (caption, column/row headers with scope);
 * every cell's Edit button carries an accessible name naming the key and
 * locale; the inline editor is a labelled text input with native
 * keyboard-operable Save/Cancel buttons, and focus moves into the editor on
 * open and back to the cell's Edit button when the edit session ends.
 *
 * Focus scope: this component owns the session-end focus return and the
 * pagination status handoff. The general focus rescue lives at the page
 * level (R3 FIX-1) so it survives this table unmounting.
 */
export function TranslationTable({
  rows,
  columns,
  caption,
  editState,
  dispatch,
  freshKey,
  sourceLocale,
  filterResetKey,
  focusTrackingRef,
  interactionDisabled,
  focusFallbackRef,
}: TranslationTableProps) {
  const editButtonRefs = useRef(new Map<string, HTMLButtonElement | null>());
  const refCallbacks = useRef(
    new Map<string, (el: HTMLButtonElement | null) => void>(),
  );
  const previousEditStatus = useRef(editState.status);
  const lastEditedCell = useRef<string | null>(null);
  const statusRef = useRef<HTMLParagraphElement>(null);
  const pendingStatusFocus = useRef(false);

  // The row page resets when the FILTER identity changes (derived during
  // render — React's supported adjust-state pattern, so the reset commits
  // with the new result set, never a frame later) and is preserved across
  // reloads that keep the same filters (R2 FIX-2).
  const [pageState, setPageState] = useState({
    resetKey: filterResetKey,
    visibleCount: ROW_PAGE_SIZE,
  });
  if (pageState.resetKey !== filterResetKey) {
    setPageState({ resetKey: filterResetKey, visibleCount: ROW_PAGE_SIZE });
  }
  const visibleCount = pageState.visibleCount;

  // Stable per-cell ref callbacks: the callback identity never changes while
  // the cell is mounted, so React never detaches/reattaches refs on
  // re-render. The cache evicts on unmount so it cannot grow without bound.
  const getRefCallback = useCallback((cellId: string) => {
    let callback = refCallbacks.current.get(cellId);
    if (callback === undefined) {
      callback = (el: HTMLButtonElement | null) => {
        if (el === null) {
          editButtonRefs.current.delete(cellId);
          refCallbacks.current.delete(cellId);
        } else {
          editButtonRefs.current.set(cellId, el);
        }
      };
      refCallbacks.current.set(cellId, callback);
    }
    return callback;
  }, []);

  const sessionActive = editState.status !== 'idle';
  const activeCellId =
    editState.status === 'idle' ? null : `${editState.key}/${editState.locale}`;
  // R4 item 1: the editor state is gated PER ROW at the render site
  // (rowEditorState below) — only the row containing the active cell
  // receives a non-null editorState, so save-state transitions re-render
  // just that row; unrelated memoized rows keep identical props.
  const editorState =
    editState.status === 'editing' ||
    editState.status === 'retryable' ||
    editState.status === 'saving'
      ? editState
      : null;

  // When an edit session ends, return focus to that cell's Edit button; when
  // the button no longer renders, fall back to the page heading. R3 FIX-3:
  // the return fires only when focus was lost to the body because the
  // focused element was removed or disabled by this re-render — a connected,
  // enabled, deliberately focused element (inside or outside the grid) is
  // never stolen from.
  useEffect(() => {
    const previous = previousEditStatus.current;
    previousEditStatus.current = editState.status;
    if (editState.status !== 'idle') {
      lastEditedCell.current = `${editState.key}/${editState.locale}`;
      return;
    }
    if (previous !== 'idle' && lastEditedCell.current !== null) {
      const active = document.activeElement;
      const focusLostToBody = active === null || active === document.body;
      const tracked = focusTrackingRef.current;
      const trackedUnfocusable =
        tracked === null ||
        !tracked.isConnected ||
        tracked.hasAttribute('disabled');
      if (focusLostToBody && trackedUnfocusable) {
        const button = editButtonRefs.current.get(lastEditedCell.current);
        if (button != null && button.isConnected && !button.disabled) {
          button.focus();
        } else {
          focusFallbackRef.current?.focus();
        }
      }
      lastEditedCell.current = null;
    }
  }, [editState, focusFallbackRef, focusTrackingRef]);

  // R2 FIX-1: a Show more click that exhausts the result set (or reaches the
  // cap) disables the button under the reader's focus; move focus
  // deliberately to the status text, which announces the new window.
  useEffect(() => {
    if (pendingStatusFocus.current) {
      pendingStatusFocus.current = false;
      statusRef.current?.focus();
    }
  });

  const pager = paginationWindow(rows.length, visibleCount);
  const visibleRows = rows.slice(0, pager.shown);
  const multiPage = rows.length > ROW_PAGE_SIZE;

  const showMore = () => {
    const next = Math.min(visibleCount + ROW_PAGE_SIZE, MAX_VISIBLE_ROWS);
    // If this click exhausts the result set or reaches the cap, the button
    // disables under the reader's focus — hand focus to the status text.
    pendingStatusFocus.current =
      next >= rows.length || next >= MAX_VISIBLE_ROWS;
    setPageState({ resetKey: filterResetKey, visibleCount: next });
  };

  return (
    <>
      <div className="table-scroll">
        <table className="translation-table">
          <caption>{caption}</caption>
          <thead>
            <tr>
              <th scope="col" className="column-key">
                Translation key
              </th>
              {columns.map((language) => (
                <th key={language.locale} scope="col">
                  {language.locale}
                  {language.locale === sourceLocale ? ' (source)' : ''}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {visibleRows.map((row) => (
              <TranslationRow
                key={row.key}
                row={row}
                columns={columns}
                activeCellId={activeCellId}
                editorState={rowEditorState(
                  editorState,
                  activeCellId,
                  row.key,
                  columns,
                )}
                sessionActive={sessionActive}
                interactionDisabled={interactionDisabled}
                dispatch={dispatch}
                freshKey={freshKey}
                focusTrackingRef={focusTrackingRef}
                getRefCallback={getRefCallback}
              />
            ))}
          </tbody>
        </table>
      </div>
      {multiPage ? (
        <div className="row-page-status">
          <p
            role="status"
            tabIndex={-1}
            ref={statusRef}
            className="row-page-status-text"
          >
            Showing {pager.shown} of {rows.length} keys.
            {pager.hidden === 0 ? ' All rows are shown.' : null}
            {pager.capped ? ' Narrow the filters to see more.' : null}
          </p>
          <button
            type="button"
            disabled={pager.showMoreDisabled}
            onClick={showMore}
          >
            Show more rows
          </button>
        </div>
      ) : null}
    </>
  );
}

interface TranslationRowProps {
  row: TableRow;
  columns: Language[];
  activeCellId: string | null;
  /** editorState is non-null only for the row containing the active cell
   *  (gated per row by rowEditorState, R4 item 1). */
  editorState: EditorSessionState | null;
  sessionActive: boolean;
  /** interactionDisabled locks Edit buttons during a stale-grid flight. */
  interactionDisabled: boolean;
  dispatch: (action: EditAction) => void;
  freshKey: () => string;
  /** focusTrackingRef is the page-owned record of the last in-region focus. */
  focusTrackingRef: RefObject<HTMLElement | null>;
  getRefCallback: (cellId: string) => (el: HTMLButtonElement | null) => void;
}

/**
 * TranslationRow is one memoized grid row: with stable props, save-state
 * transitions and keystrokes never re-render unrelated rows. Session
 * start/end transitions re-render every visible row because each Edit
 * button's disabled state must flip (see the file header, R3 FIX-4). The
 * inline editor is rendered by the active row itself.
 */
const TranslationRow = memo(function TranslationRow({
  row,
  columns,
  activeCellId,
  editorState,
  sessionActive,
  interactionDisabled,
  dispatch,
  freshKey,
  focusTrackingRef,
  getRefCallback,
}: TranslationRowProps) {
  return (
    <tr>
      <th scope="row" className="column-key">
        {row.key}
      </th>
      {columns.map((language) => {
        const cellId = `${row.key}/${language.locale}`;
        const cell = row.cells.get(language.locale);
        const isActive = activeCellId === cellId;
        return (
          <td key={language.locale}>
            {isActive && editorState !== null ? (
              <CellEditor
                state={editorState}
                dispatch={dispatch}
                freshKey={freshKey}
                focusTrackingRef={focusTrackingRef}
              />
            ) : (
              <>
                {cell !== undefined ? (
                  <CellValue cell={cell} />
                ) : (
                  // MAJOR-5: a cell excluded by the active value-state filter
                  // is explicitly marked and offers no Edit action.
                  <span className="cell-filtered">Filtered out</span>
                )}
                {cell !== undefined ? (
                  <button
                    type="button"
                    className="edit-button"
                    aria-label={`Edit ${row.key} (${language.locale})`}
                    disabled={sessionActive || interactionDisabled}
                    ref={getRefCallback(cellId)}
                    onClick={() =>
                      dispatch({
                        type: 'begin',
                        key: row.key,
                        locale: language.locale,
                        baseVersion: Number.parseInt(cell.valueRevision, 10),
                        currentValue: cell.value,
                      })
                    }
                  >
                    Edit
                  </button>
                ) : null}
              </>
            )}
          </td>
        );
      })}
    </tr>
  );
});

interface CellEditorProps {
  state: EditorSessionState;
  dispatch: (action: EditAction) => void;
  freshKey: () => string;
  /** focusTrackingRef is the page-owned record of the last in-region focus. */
  focusTrackingRef: RefObject<HTMLElement | null>;
}

/**
 * CellEditor is the inline editor rendered inside the active cell. The draft
 * is LOCAL component state (MAJOR-6): keystrokes never re-render the grid,
 * and the save action carries the draft into the state machine.
 *
 * Focus handling (R2 FIX-5/FIX-6, R3 FIX-3): the input takes focus while
 * interactive; while a write is in flight the input is disabled (which would
 * drop focus to the body), so a focusable saving status takes focus instead.
 * When the save settles, the input re-claims focus only when focus was lost
 * to the body because the focused element was removed or disabled — never
 * stolen from a connected, enabled, deliberately focused element.
 */
function CellEditor({
  state,
  dispatch,
  freshKey,
  focusTrackingRef,
}: CellEditorProps) {
  const inputId = useId();
  const inputRef = useRef<HTMLInputElement>(null);
  const statusRef = useRef<HTMLParagraphElement>(null);
  const [draft, setDraft] = useState(state.draft);
  const previousStatus = useRef(state.status);

  // Mount: focus the input when interactive; when the editor mounts directly
  // into a saving state (the conflict "Overwrite" flow) the input is disabled,
  // so the saving status takes focus instead of dropping it to the body.
  useEffect(() => {
    if (state.status === 'saving') {
      statusRef.current?.focus();
    } else {
      inputRef.current?.focus();
    }
    // Mount-only: the transition effect below handles later changes.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    const previous = previousStatus.current;
    previousStatus.current = state.status;
    if (state.status === 'saving' && previous !== 'saving') {
      // The input disables on save; hand focus to the saving status so it
      // never drops to the body mid-write (R2 FIX-6).
      statusRef.current?.focus();
      return;
    }
    if (
      previous === 'saving' &&
      (state.status === 'editing' || state.status === 'retryable')
    ) {
      // Re-claim the input after a failed save — but only when focus was
      // lost to the body because the focused element was removed or disabled
      // by this re-render (R3 FIX-3); a connected, enabled, deliberately
      // focused element is never stolen from. The tracked element is the
      // page-owned record of the last in-region focus. R4 item 6: the
      // never-steal half of this guard is proven end to end by the
      // editor_reclaim_not_stolen scenario (mutation M4 evidence).
      const active = document.activeElement;
      const focusLostToBody = active === null || active === document.body;
      const tracked = focusTrackingRef.current;
      const trackedUnfocusable =
        tracked === null ||
        !tracked.isConnected ||
        tracked.hasAttribute('disabled');
      if (focusLostToBody && trackedUnfocusable) {
        inputRef.current?.focus();
      }
    }
  }, [state.status, focusTrackingRef]);

  const busy = state.status === 'saving';
  const label = `Value for ${state.key} (${state.locale})`;
  const isUnchangedRetry =
    state.status === 'retryable' && draft === state.draft;

  const save = () => {
    if (!busy) {
      dispatch({ type: 'save', freshKey: freshKey(), draft });
    }
  };

  return (
    <div className="cell-editor">
      <p>
        <label htmlFor={inputId}>{label}</label>
      </p>
      {busy ? (
        <p
          role="status"
          tabIndex={-1}
          ref={statusRef}
          className="editor-saving"
        >
          Saving {label}…
        </p>
      ) : null}
      <input
        id={inputId}
        ref={inputRef}
        type="text"
        dir="auto"
        value={draft}
        disabled={busy}
        onChange={(event) => setDraft(event.target.value)}
        onKeyDown={(event) => {
          // Never hijack IME composition (CJK input) keystrokes.
          if (event.nativeEvent.isComposing) {
            return;
          }
          if (event.key === 'Enter') {
            event.preventDefault();
            save();
          } else if (event.key === 'Escape' && !busy) {
            dispatch({ type: 'cancel' });
          }
        }}
      />
      {state.status === 'editing' && state.errorMessage !== null ? (
        <p role="alert" className="form-error">
          {state.errorMessage}
        </p>
      ) : null}
      {state.status === 'retryable' ? (
        <p role="alert" className="form-error">
          {state.message}{' '}
          {isUnchangedRetry
            ? 'Retry resends the identical request.'
            : 'The draft changed; saving sends it as a new write with a fresh key.'}
        </p>
      ) : null}
      <p>
        <button type="button" disabled={busy} onClick={save}>
          {isUnchangedRetry ? 'Retry' : busy ? 'Saving…' : 'Save'}
        </button>{' '}
        <button
          type="button"
          disabled={busy}
          onClick={() => dispatch({ type: 'cancel' })}
        >
          Cancel
        </button>
      </p>
    </div>
  );
}

// ---------------------------------------------------------------------------
// P4-008 fix round (F-3/F-5): the review workspace's bounded, memoized row
// rendering. The review data may accumulate without bound (every loaded page
// is reassembled for the apply), but the RENDERED row count is bounded by a
// visible window per the P2-010 pattern (ADR-0041 MAJOR-6): an initial window
// of REVIEW_ROW_WINDOW_PAGE rows, grown one window per deliberate Show more
// click, hard-capped at REVIEW_MAX_VISIBLE_ROWS. Every row is a memoized
// component whose prop is one immutable detail/key object (mergeDetailPage
// shares untouched entries), so keystrokes in unrelated fields — which
// re-render the page container — never re-render the row list.
// ---------------------------------------------------------------------------

/**
 * REVIEW_ROW_WINDOW_PAGE is the initial rendered window (and the Show more
 * growth step) of the review workspace's accumulated row lists (F-5).
 */
export const REVIEW_ROW_WINDOW_PAGE = 50;

/**
 * REVIEW_MAX_VISIBLE_ROWS hard-caps the rendered review rows (F-5). The
 * loaded DATA is never truncated — reassembly and the apply need every row —
 * only the rendered window is bounded; beyond the cap the status text says so
 * and directs the reader to narrow the review.
 */
export const REVIEW_MAX_VISIBLE_ROWS = 200;

/**
 * formatReviewValue renders one side of a value cell as text: missing and
 * present-empty stay distinct (DOM-009) with explicit TEXT indicators.
 * Exported for the row components and the static-markup tests.
 */
export function formatReviewValue(value: string | null): string {
  if (value === null) {
    return 'Missing';
  }
  if (value === '') {
    return 'Empty ("")';
  }
  return value;
}

/**
 * ReviewDetailRow renders one reassembled value-detail row (F-5): a memoized
 * component whose only prop is one immutable DiffDetailWire, so unrelated
 * page re-renders (textarea keystrokes, busy toggles) bail out of the row
 * entirely. All change meaning is TEXT (ChangeBadge words), never color-only
 * (WCAG 1.4.1); values render dir="auto" for Unicode/RTL content (CLT-006).
 */
export const ReviewDetailRow = memo(function ReviewDetailRow({
  detail,
}: {
  detail: DiffDetailWire;
}) {
  return (
    <li className="review-detail-row">
      <ChangeBadge changeType={detail.changeType} />{' '}
      <strong>
        {detail.namespaceSlug} / {detail.translationKey}
      </strong>
      <ul>
        {detail.values.map((value) => (
          <li key={value.locale}>
            <ChangeBadge changeType={value.changeType} /> {value.locale}: source{' '}
            <span dir="auto">{formatReviewValue(value.sourceValue)}</span> →
            target{' '}
            <span dir="auto">{formatReviewValue(value.targetValue)}</span>
          </li>
        ))}
      </ul>
    </li>
  );
});

/**
 * ReviewKeyRow renders one key-summary row (F-5) — memoized on the immutable
 * summary object for the same reason as ReviewDetailRow.
 */
export const ReviewKeyRow = memo(function ReviewKeyRow({
  keySummary,
}: {
  keySummary: DiffReviewKeySummaryWire;
}) {
  return (
    <li className="review-key-row">
      <ChangeBadge changeType={keySummary.changeType} />{' '}
      <strong>
        {keySummary.namespaceSlug} / {keySummary.translationKey}
      </strong>{' '}
      — created {keySummary.createdValues}, modified {keySummary.modifiedValues}
      , deleted {keySummary.deletedValues}, missing {keySummary.missingValues},
      unchanged {keySummary.unchangedValues}
    </li>
  );
});

/**
 * WindowedDetailRows renders an accumulated detail list inside a bounded
 * visible window (F-5). The component is memoized on the details array
 * identity (stable across unrelated re-renders because the reducer state is
 * untouched) and owns its window state; a Show more click that exhausts the
 * list or reaches the cap disables the button under the reader's focus, so —
 * per the grid's R2 FIX-1 — focus moves deliberately to the status text,
 * which announces the new window.
 */
export const WindowedDetailRows = memo(function WindowedDetailRows({
  details,
  emptyMessage,
  rowNoun,
}: {
  details: DiffDetailWire[];
  emptyMessage: string;
  rowNoun: string;
}) {
  const [visibleCount, setVisibleCount] = useState(REVIEW_ROW_WINDOW_PAGE);
  const statusRef = useRef<HTMLParagraphElement>(null);
  const pendingStatusFocus = useRef(false);

  useEffect(() => {
    if (pendingStatusFocus.current) {
      pendingStatusFocus.current = false;
      statusRef.current?.focus();
    }
  });

  const pager = paginationWindow(
    details.length,
    visibleCount,
    REVIEW_MAX_VISIBLE_ROWS,
  );
  const shown = details.slice(0, pager.shown);

  const showMore = () => {
    const next = Math.min(
      visibleCount + REVIEW_ROW_WINDOW_PAGE,
      REVIEW_MAX_VISIBLE_ROWS,
    );
    // If this click exhausts the list or reaches the cap, the button
    // disables under the reader's focus — hand focus to the status text.
    pendingStatusFocus.current =
      next >= details.length || next >= REVIEW_MAX_VISIBLE_ROWS;
    setVisibleCount(next);
  };

  return (
    <div className="review-window">
      {details.length === 0 ? (
        <p>{emptyMessage}</p>
      ) : (
        <ul className="review-details">
          {shown.map((detail) => (
            <ReviewDetailRow key={detailKey(detail)} detail={detail} />
          ))}
        </ul>
      )}
      {details.length > 0 ? (
        <p
          role="status"
          className="review-window-status"
          tabIndex={-1}
          ref={statusRef}
        >
          Showing {pager.shown} of {details.length} {rowNoun}
          {pager.hidden > 0 ? ` — ${pager.hidden} more not yet shown` : ''}.
        </p>
      ) : null}
      {pager.hidden > 0 ? (
        <p>
          <button
            type="button"
            onClick={showMore}
            disabled={pager.showMoreDisabled}
          >
            Show more {rowNoun}
          </button>
        </p>
      ) : null}
      {pager.capped ? (
        <p className="review-window-capped">
          The rendered window is capped at {REVIEW_MAX_VISIBLE_ROWS} rows. The
          loaded data is complete — narrow the review (a fresh preview over a
          smaller change set) to inspect the remaining rows.
        </p>
      ) : null}
    </div>
  );
});

/**
 * WindowedKeyRows is the key-summary form of WindowedDetailRows (F-5) — the
 * same bounded window, memoization, and focus-handling pattern over
 * DiffReviewKeySummaryWire rows.
 */
export const WindowedKeyRows = memo(function WindowedKeyRows({
  keys,
  emptyMessage,
  rowNoun,
}: {
  keys: DiffReviewKeySummaryWire[];
  emptyMessage: string;
  rowNoun: string;
}) {
  const [visibleCount, setVisibleCount] = useState(REVIEW_ROW_WINDOW_PAGE);
  const statusRef = useRef<HTMLParagraphElement>(null);
  const pendingStatusFocus = useRef(false);

  useEffect(() => {
    if (pendingStatusFocus.current) {
      pendingStatusFocus.current = false;
      statusRef.current?.focus();
    }
  });

  const pager = paginationWindow(
    keys.length,
    visibleCount,
    REVIEW_MAX_VISIBLE_ROWS,
  );
  const shown = keys.slice(0, pager.shown);

  const showMore = () => {
    const next = Math.min(
      visibleCount + REVIEW_ROW_WINDOW_PAGE,
      REVIEW_MAX_VISIBLE_ROWS,
    );
    pendingStatusFocus.current =
      next >= keys.length || next >= REVIEW_MAX_VISIBLE_ROWS;
    setVisibleCount(next);
  };

  return (
    <div className="review-window">
      {keys.length === 0 ? (
        <p>{emptyMessage}</p>
      ) : (
        <ul className="review-keys">
          {shown.map((keySummary) => (
            <ReviewKeyRow key={detailKey(keySummary)} keySummary={keySummary} />
          ))}
        </ul>
      )}
      {keys.length > 0 ? (
        <p
          role="status"
          className="review-window-status"
          tabIndex={-1}
          ref={statusRef}
        >
          Showing {pager.shown} of {keys.length} {rowNoun}
          {pager.hidden > 0 ? ` — ${pager.hidden} more not yet shown` : ''}.
        </p>
      ) : null}
      {pager.hidden > 0 ? (
        <p>
          <button
            type="button"
            onClick={showMore}
            disabled={pager.showMoreDisabled}
          >
            Show more {rowNoun}
          </button>
        </p>
      ) : null}
      {pager.capped ? (
        <p className="review-window-capped">
          The rendered window is capped at {REVIEW_MAX_VISIBLE_ROWS} rows. The
          loaded data is complete — narrow the review (a fresh preview over a
          smaller change set) to inspect the remaining rows.
        </p>
      ) : null}
    </div>
  );
});

/**
 * ReviewExportView renders the receipt-bound full diff export as INSPECTABLE
 * CONTENT (F-3) — the actual detail rows with their per-locale values and the
 * actual key summaries, inside the same bounded windows as the paginated
 * lists — not just a counts line. Exported as a pure presentational component
 * so the static-markup tests pin the rendered content directly.
 */
export function ReviewExportView({
  document,
}: {
  document: ReviewExportDocument;
}) {
  return (
    <div className="review-export">
      <h4>Full diff export</h4>
      <p>
        Export of {document.source} → {document.target}:{' '}
        {document.details.length} detail entries, {document.keys.length} key
        summaries, locales {document.locales.join(', ')}.
      </p>
      <ReviewSummaryCounts summary={document.summary} />
      <h5>Exported value details</h5>
      <WindowedDetailRows
        details={document.details}
        emptyMessage="The export contains no value-level changes."
        rowNoun="exported detail rows"
      />
      <h5>Exported key summaries</h5>
      <WindowedKeyRows
        keys={document.keys}
        emptyMessage="The export contains no key summaries."
        rowNoun="exported key rows"
      />
    </div>
  );
}
