// Data-loading page containers for the SPA translation slice (P2-010). Each
// page loads its data through the injected ApiClient and renders the
// presentational components from ./components; the interactive behavior is
// verified end to end by the SPA driver suites.
//
// Focus architecture (R3 FIX-1/FIX-3, ADR-0041): the general focus rescue
// lives at the PAGE level inside a persistent grid region, so it survives the
// translation table unmounting (empty result set, failed reload). It runs
// after every commit: when the element that held focus inside the region
// became unfocusable (unmounted or disabled) while focus fell to the body,
// focus moves to the contextual target — the error alert, the empty-state
// message, or the page heading. Focus the reader deliberately moved to a
// connected, enabled element is never stolen. The table owns only the
// session-end focus return (guarded the same way) and the pagination status
// handoff.
//
// Stale-grid lock (R3 FIX-2): while a server-side filter reload is in flight
// over previous data, the grid announces the pending update and locks its
// Edit buttons, so an edit can never begin on a row the incoming filter
// excludes (which would orphan the session when the reload lands). Post-save
// reload flights (same filter identity) are deliberately NOT locked —
// extending the lock would disable the very Edit button the session-end focus
// return targets; see ADR-0041 known limitation (b)(6).
//
// Earlier dispositions (rounds 1-2, ADR-0041): the save runs from the
// dispatch wrapper with per-attempt currency checks (MAJOR-1); the locale
// filter selects columns client-side with the source column guaranteed
// (MAJOR-5); loaders run concurrently and the grid paginates (MAJOR-6); the
// post-write read-back is eliminated and latestCell is keyed to the cell.

import {
  useCallback,
  useEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  type MouseEvent,
  type RefObject,
} from 'react';
import type {
  ApiClient,
  Application,
  Cell,
  Environment,
  Language,
  Namespace,
} from './api';
import type { ApplyOutcome, PreviewOutcome, ReviewExportDocument } from './api';
import {
  ConflictAlert,
  FilterBar,
  ReviewSummaryCounts,
  ReviewExportView,
  StatusMessage,
  TranslationTable,
  WindowedDetailRows,
  WindowedKeyRows,
  type FilterValues,
  type TableRow,
} from './components';
import { canonicalStringify } from './canonicaljson';
import {
  classifySaveFailure,
  editingReducer,
  IDLE,
  type EditAction,
  type EditState,
} from './editing';
import {
  applicationPath,
  environmentPath,
  environmentReviewPath,
  translationTablePath,
} from './router';
import {
  buildDesiredState,
  classifyApplyFailure,
  collectNamespaceCells,
  copyApplyBody,
  DESIRED_STATE_FETCH_CONCURRENCY,
  reviewFocusTarget,
  reviewReducer,
  REVIEW_IDLE,
  type ReviewAction,
  type ReviewSession,
  type ReviewState,
} from './review';

interface PageCommonProps {
  api: ApiClient;
  headingRef: RefObject<HTMLHeadingElement | null>;
  navigate: (event: MouseEvent<HTMLAnchorElement>, pathname: string) => void;
  freshKey: () => string;
}

interface AsyncState<T> {
  data: T | null;
  error: string | null;
  loading: boolean;
}

/**
 * useAsync runs one loader and exposes its data/error/loading state plus a
 * reload trigger. The loader identity is carried by deps; generation forces
 * a re-run after mutations.
 */
function useAsync<T>(
  loader: () => Promise<T>,
  deps: readonly unknown[],
): AsyncState<T> & { reload: () => void } {
  const [state, setState] = useState<AsyncState<T>>({
    data: null,
    error: null,
    loading: true,
  });
  const [generation, setGeneration] = useState(0);

  useEffect(() => {
    let cancelled = false;
    setState((previous) => ({
      data: previous.data,
      error: null,
      loading: true,
    }));
    loader()
      .then((data) => {
        if (!cancelled) {
          setState({ data, error: null, loading: false });
        }
      })
      .catch((error: unknown) => {
        if (!cancelled) {
          const message =
            error instanceof Error ? error.message : 'the request failed';
          setState({ data: null, error: message, loading: false });
        }
      });
    return () => {
      cancelled = true;
    };
    // The caller controls re-loading through deps and generation.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, generation]);

  const reload = useCallback(() => setGeneration((value) => value + 1), []);
  return { ...state, reload };
}

/**
 * LoadError renders a load failure as an assertive alert. When onRetry is
 * provided (the grid error state, R4 item 8), a Retry button re-triggers the
 * load — re-applying unchanged filters would not, because the loader deps are
 * unchanged. The button renders OUTSIDE the alert paragraph: no interactive
 * control inside a live region. Exported for static-markup tests.
 */
export function LoadError({
  message,
  focusRef,
  onRetry,
}: {
  message: string;
  /** focusRef makes the alert a focus target for the page-level rescue. */
  focusRef?: RefObject<HTMLParagraphElement | null>;
  /** onRetry offers a Retry button that re-runs the loader. */
  onRetry?: () => void;
}) {
  return (
    <>
      <p
        role="alert"
        tabIndex={focusRef ? -1 : undefined}
        ref={focusRef}
        className="form-error"
      >
        Could not load this page: {message}
      </p>
      {onRetry !== undefined ? (
        <p className="load-retry">
          <button type="button" onClick={onRetry}>
            Retry
          </button>
        </p>
      ) : null}
    </>
  );
}

/** ApplicationsPage lists the applications the caller can access. */
export function ApplicationsPage({
  api,
  headingRef,
  navigate,
}: PageCommonProps) {
  const state = useAsync<Application[]>(() => api.listApplications(), [api]);

  return (
    <>
      <h1 className="page-title" ref={headingRef} tabIndex={-1}>
        Applications
      </h1>
      {state.error !== null ? <LoadError message={state.error} /> : null}
      {state.loading && state.data === null ? (
        <p role="status">Loading applications…</p>
      ) : null}
      {state.data !== null && state.data.length === 0 ? (
        <p>No applications are available for your account.</p>
      ) : null}
      {state.data !== null && state.data.length > 0 ? (
        <table className="structure-table">
          <caption>Applications</caption>
          <thead>
            <tr>
              <th scope="col">Slug</th>
              <th scope="col">Display name</th>
              <th scope="col">Source locale</th>
            </tr>
          </thead>
          <tbody>
            {state.data.map((application) => (
              <tr key={application.applicationSlug}>
                <th scope="row">
                  <a
                    href={applicationPath(application.applicationSlug)}
                    onClick={(event) =>
                      navigate(
                        event,
                        applicationPath(application.applicationSlug),
                      )
                    }
                  >
                    {application.applicationSlug}
                  </a>
                </th>
                <td>{application.displayName}</td>
                <td>{application.sourceLocale}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}
    </>
  );
}

interface StructureData {
  environments: Environment[];
  namespaces: Namespace[];
  languages: Language[];
}

async function loadStructure(
  api: ApiClient,
  application: string,
): Promise<StructureData> {
  // Concurrent reads: no sequential request waterfall.
  const [environments, namespaces, languages] = await Promise.all([
    api.listEnvironments(application),
    api.listNamespaces(application),
    api.listLanguages(application),
  ]);
  return { environments, namespaces, languages };
}

/** ApplicationStructurePage renders one application's structure. */
export function ApplicationStructurePage({
  api,
  application,
  headingRef,
  navigate,
}: PageCommonProps & { application: string }) {
  const state = useAsync<StructureData>(
    () => loadStructure(api, application),
    [api, application],
  );

  return (
    <>
      <h1 className="page-title" ref={headingRef} tabIndex={-1}>
        Application {application}
      </h1>
      <p>
        <a
          href="/applications"
          onClick={(event) => navigate(event, '/applications')}
        >
          All applications
        </a>
      </p>
      {state.error !== null ? <LoadError message={state.error} /> : null}
      {state.loading && state.data === null ? (
        <p role="status">Loading structure…</p>
      ) : null}
      {state.data !== null ? (
        <>
          <section aria-labelledby="environments-heading">
            <h2 id="environments-heading">Environments</h2>
            {state.data.environments.length === 0 ? (
              <p>This application has no environments.</p>
            ) : (
              <ul>
                {state.data.environments.map((environment) => (
                  <li key={environment.environmentSlug}>
                    <a
                      href={environmentPath(
                        application,
                        environment.environmentSlug,
                      )}
                      onClick={(event) =>
                        navigate(
                          event,
                          environmentPath(
                            application,
                            environment.environmentSlug,
                          ),
                        )
                      }
                    >
                      {environment.environmentSlug}
                    </a>{' '}
                    — {environment.displayName}
                  </li>
                ))}
              </ul>
            )}
          </section>
          <section aria-labelledby="namespaces-heading">
            <h2 id="namespaces-heading">Namespaces</h2>
            {state.data.namespaces.length === 0 ? (
              <p>This application has no namespaces.</p>
            ) : (
              <ul>
                {state.data.namespaces.map((namespace) => (
                  <li key={namespace.namespaceSlug}>
                    {namespace.namespaceSlug} — {namespace.displayName}
                  </li>
                ))}
              </ul>
            )}
          </section>
          <section aria-labelledby="languages-heading">
            <h2 id="languages-heading">Languages</h2>
            {state.data.languages.length === 0 ? (
              <p>This application has no languages.</p>
            ) : (
              <ul>
                {state.data.languages.map((language) => (
                  <li key={language.locale}>
                    {language.locale}
                    {language.displayName !== null
                      ? ` — ${language.displayName}`
                      : ''}
                    {language.warning !== null
                      ? ` — warning: ${language.warning}`
                      : ''}
                  </li>
                ))}
              </ul>
            )}
          </section>
        </>
      ) : null}
    </>
  );
}

/** EnvironmentPage renders one environment's namespaces and languages. */
export function EnvironmentPage({
  api,
  application,
  environment,
  headingRef,
  navigate,
}: PageCommonProps & { application: string; environment: string }) {
  const state = useAsync<StructureData>(
    () => loadStructure(api, application),
    [api, application, environment],
  );

  return (
    <>
      <h1 className="page-title" ref={headingRef} tabIndex={-1}>
        Environment {environment}
      </h1>
      <p>
        <a
          href={applicationPath(application)}
          onClick={(event) => navigate(event, applicationPath(application))}
        >
          Application {application}
        </a>
      </p>
      <p>
        <a
          href={environmentReviewPath(application, environment)}
          onClick={(event) =>
            navigate(event, environmentReviewPath(application, environment))
          }
        >
          Review diff / copy / replace for {environment}
        </a>
      </p>
      {state.error !== null ? <LoadError message={state.error} /> : null}
      {state.loading && state.data === null ? (
        <p role="status">Loading environment…</p>
      ) : null}
      {state.data !== null ? (
        <>
          <section aria-labelledby="namespace-list-heading">
            <h2 id="namespace-list-heading">Namespaces</h2>
            {state.data.namespaces.length === 0 ? (
              <p>This application has no namespaces.</p>
            ) : (
              <ul>
                {state.data.namespaces.map((namespace) => (
                  <li key={namespace.namespaceSlug}>
                    <a
                      href={translationTablePath(
                        application,
                        environment,
                        namespace.namespaceSlug,
                      )}
                      onClick={(event) =>
                        navigate(
                          event,
                          translationTablePath(
                            application,
                            environment,
                            namespace.namespaceSlug,
                          ),
                        )
                      }
                    >
                      {namespace.namespaceSlug}
                    </a>{' '}
                    — {namespace.displayName}
                  </li>
                ))}
              </ul>
            )}
          </section>
          <section aria-labelledby="language-list-heading">
            <h2 id="language-list-heading">Languages</h2>
            <ul>
              {state.data.languages.map((language) => (
                <li key={language.locale}>{language.locale}</li>
              ))}
            </ul>
          </section>
        </>
      ) : null}
    </>
  );
}

interface TranslationsPageProps extends PageCommonProps {
  application: string;
  environment: string;
  namespace: string;
}

interface TableData {
  application: Application;
  languages: Language[];
  cells: Cell[];
  /**
   * filterKey is the server-side filter identity the data was loaded under,
   * captured at load start — compared against the current identity to detect
   * a stale grid during a filter flight (R3 FIX-2).
   */
  filterKey: string;
}

/** pivotRows groups the flat cell list into key rows (exported for tests). */
export function pivotRows(cells: Cell[], columns: Language[]): TableRow[] {
  const columnLocales = new Set(columns.map((language) => language.locale));
  const byKey = new Map<string, Map<string, Cell>>();
  for (const cell of cells) {
    if (!columnLocales.has(cell.locale)) {
      continue;
    }
    let row = byKey.get(cell.translationKey);
    if (row === undefined) {
      row = new Map<string, Cell>();
      byKey.set(cell.translationKey, row);
    }
    row.set(cell.locale, cell);
  }
  return [...byKey.entries()]
    .map(([key, rowCells]) => ({ key, cells: rowCells }))
    .sort((a, b) => (a.key < b.key ? -1 : a.key > b.key ? 1 : 0));
}

/**
 * selectVisibleColumns applies the locale filter as a client-side column
 * selection (MAJOR-5): the chosen locale column is shown next to the PINNED
 * source-locale column, which keeps real data under every filter. Exported
 * for unit tests.
 */
export function selectVisibleColumns(
  columns: Language[],
  localeFilter: string,
  sourceLocale: string | null,
): Language[] {
  if (localeFilter === '') {
    return columns;
  }
  return columns.filter(
    (language) =>
      language.locale === localeFilter || language.locale === sourceLocale,
  );
}

/** A saving attempt as captured when the machine entered the saving state. */
type SavingAttempt = Extract<EditState, { status: 'saving' }>;

/** LatestCell keys the conflict read-back to the edited cell (minor). */
interface LatestCell {
  key: string;
  locale: string;
  cell: Cell;
}

/**
 * TranslationsPage renders the translation grid for one
 * environment/namespace with structured filters (DOM-012), inline editing
 * with API-008 ULID idempotency, and accessible conflict/expired display
 * (CLT-006).
 */
export function TranslationsPage({
  api,
  application,
  environment,
  namespace,
  headingRef,
  navigate,
  freshKey,
}: TranslationsPageProps) {
  const [filters, setFilters] = useState<FilterValues>({
    locale: '',
    valueState: '',
    keyPrefix: '',
  });
  const [appliedFilters, setAppliedFilters] = useState<FilterValues>(filters);
  const [editState, baseDispatch] = useReducer(editingReducer, IDLE);
  const [latestCell, setLatestCell] = useState<LatestCell | null>(null);

  // The server-side filter identity (locale is client-side and never
  // refetches). The loader captures it at load start into TableData.filterKey.
  const serverFilterKey = `${appliedFilters.valueState}|${appliedFilters.keyPrefix}`;
  const filterResetKey = `${appliedFilters.locale}|${serverFilterKey}`;

  // R3 FIX-1: page-level focus tracking and rescue. The grid region persists
  // across loading / error / empty / table states, so the rescue survives the
  // table unmounting. Focus moves only when it fell to the body because the
  // tracked element became unfocusable (unmounted or disabled) — a connected,
  // enabled, deliberately focused element is never stolen from (R3 FIX-3).
  const gridRegionRef = useRef<HTMLDivElement>(null);
  const lastFocusedElement = useRef<HTMLElement | null>(null);
  const emptyRef = useRef<HTMLParagraphElement>(null);
  const errorRef = useRef<HTMLParagraphElement>(null);

  useEffect(() => {
    const element = lastFocusedElement.current;
    if (element === null) {
      return;
    }
    const focusable = element.isConnected && !element.hasAttribute('disabled');
    if (focusable) {
      return;
    }
    lastFocusedElement.current = null;
    const active = document.activeElement;
    if (active === null || active === document.body) {
      const target = errorRef.current ?? emptyRef.current ?? headingRef.current;
      target?.focus();
    }
  });

  // The authoritative machine state mirror: every transition flows through
  // applyAction, so the ref never drifts from the rendered state. Save
  // outcomes compare against it before applying (MAJOR-1).
  const stateRef = useRef<EditState>(IDLE);
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const grid = useAsync<TableData>(async () => {
    // Concurrent reads: application (source locale), languages, cells.
    // The locale filter selects columns client-side (MAJOR-5) so the
    // source column keeps real data; value-state and key-prefix filters
    // remain server-side. The loader deps below name only the server-side
    // filters, so a locale-filter change re-selects columns without a
    // redundant refetch. The server-side filter identity is captured at
    // load start for stale-grid detection (R3 FIX-2).
    const filterKey = serverFilterKey;
    const [applicationInfo, languages, cells] = await Promise.all([
      api.getApplication(application),
      api.listLanguages(application),
      api.listCells(application, environment, namespace, {
        valueState: appliedFilters.valueState || undefined,
        keyPrefix: appliedFilters.keyPrefix || undefined,
      }),
    ]);
    return { application: applicationInfo, languages, cells, filterKey };
  }, [
    api,
    application,
    environment,
    namespace,
    appliedFilters.valueState,
    appliedFilters.keyPrefix,
  ]);

  const sourceLocale = grid.data?.application.sourceLocale ?? null;
  const columns = useMemo(
    () => grid.data?.languages ?? [],
    [grid.data?.languages],
  );
  const visibleColumns = useMemo(
    () => selectVisibleColumns(columns, appliedFilters.locale, sourceLocale),
    [columns, appliedFilters.locale, sourceLocale],
  );
  const rows = useMemo(
    () => pivotRows(grid.data?.cells ?? [], visibleColumns),
    [grid.data?.cells, visibleColumns],
  );

  // R3 FIX-2: a stale grid is previous data still rendered while a
  // server-side filter reload is in flight. Its Edit buttons lock (the table
  // receives interactionDisabled) and the region announces the pending
  // update, so an edit can never begin on a row the incoming filter excludes.
  const staleGrid =
    grid.loading &&
    grid.data !== null &&
    grid.data.filterKey !== serverFilterKey;

  const applyAction = useCallback((action: EditAction): EditState => {
    const next = editingReducer(stateRef.current, action);
    stateRef.current = next;
    baseDispatch(action);
    // R2 minor: a stale conflict read-back must never leak into a later
    // session — clear it when a new edit begins or a session ends.
    if (action.type === 'begin' || next.status === 'idle') {
      setLatestCell(null);
    }
    return next;
  }, []);

  const isCurrentAttempt = useCallback((attempt: SavingAttempt): boolean => {
    const current = stateRef.current;
    return (
      current.status === 'saving' &&
      current.idempotencyKey === attempt.idempotencyKey &&
      current.key === attempt.key &&
      current.locale === attempt.locale
    );
  }, []);

  // The save execution lives in the dispatch path, not in an effect keyed on
  // the whole edit state (MAJOR-1): an attempt's outcome is applied only
  // while that attempt is still current, so it is never swallowed by an
  // effect cleanup and never misapplied to a newer session.
  const gridReload = grid.reload;
  const runSave = useCallback(
    async (attempt: SavingAttempt) => {
      let result: { replayed: boolean };
      try {
        result = await api.putValue(
          application,
          environment,
          namespace,
          attempt.key,
          attempt.locale,
          attempt.draft,
          {
            baseVersion: attempt.baseVersion,
            idempotencyKey: attempt.idempotencyKey,
          },
        );
      } catch (error) {
        if (!mountedRef.current || !isCurrentAttempt(attempt)) {
          return;
        }
        const failure = classifySaveFailure(error);
        if (failure.kind === 'revision_conflict') {
          // The conflict read-back is a SEPARATE request from the write: its
          // failure must not misattribute the write outcome. The conflict is
          // surfaced either way; the latest value is shown when available.
          try {
            const current = await api.getValue(
              application,
              environment,
              namespace,
              attempt.key,
              attempt.locale,
            );
            if (!mountedRef.current || !isCurrentAttempt(attempt)) {
              return;
            }
            setLatestCell({
              key: attempt.key,
              locale: attempt.locale,
              cell: current,
            });
          } catch {
            // The read-back failed; the conflict still stands on its own.
          }
          if (mountedRef.current && isCurrentAttempt(attempt)) {
            applyAction({ type: 'save-failed', failure });
          }
          return;
        }
        applyAction({ type: 'save-failed', failure });
        return;
      }
      // The write succeeded: report it immediately. The grid reload refreshes
      // the cell authoritatively — no separate post-write read-back request.
      if (!mountedRef.current || !isCurrentAttempt(attempt)) {
        return;
      }
      applyAction({ type: 'save-succeeded', replayed: result.replayed });
      gridReload();
    },
    [
      api,
      application,
      environment,
      namespace,
      isCurrentAttempt,
      applyAction,
      gridReload,
    ],
  );

  const dispatch = useCallback(
    (action: EditAction) => {
      const previous = stateRef.current;
      const next = applyAction(action);
      if (next.status === 'saving' && previous.status !== 'saving') {
        void runSave(next);
      }
    },
    [applyAction, runSave],
  );

  // R3 ux minor: the overwrite resolution is offered only when the conflict
  // read-back produced the current server revision for THIS cell — otherwise
  // the overwrite would send baseVersion 0 against a present value and draw a
  // deterministic second 409. Without a read-back the reader reloads latest or
  // saves as a new edit, and the detail says so explicitly.
  const matchingLatestCell =
    latestCell !== null &&
    (editState.status === 'conflict' || editState.status === 'expired') &&
    latestCell.key === editState.key &&
    latestCell.locale === editState.locale
      ? latestCell.cell
      : null;

  const conflictActions = (): { label: string; onSelect: () => void }[] => {
    if (
      editState.status === 'conflict' &&
      editState.code === 'revision_conflict'
    ) {
      const actions = [
        {
          label: 'Reload latest',
          onSelect: () => {
            grid.reload();
            dispatch({ type: 'reload-latest' });
          },
        },
      ];
      if (matchingLatestCell !== null && editState.status === 'conflict') {
        actions.push({
          label: 'Overwrite with my edit',
          onSelect: () =>
            dispatch({
              type: 'overwrite',
              freshKey: freshKey(),
              baseVersion: Number.parseInt(
                matchingLatestCell.valueRevision,
                10,
              ),
            }),
        });
      } else {
        actions.push({
          label: 'Save as a new edit',
          onSelect: () => dispatch({ type: 'restart' }),
        });
      }
      return actions;
    }
    if (editState.status === 'conflict') {
      return [
        {
          label: 'Save as a new edit',
          onSelect: () => dispatch({ type: 'restart' }),
        },
      ];
    }
    if (editState.status === 'expired') {
      return [
        {
          label: 'Start a new edit',
          onSelect: () => dispatch({ type: 'restart' }),
        },
      ];
    }
    return [];
  };

  const conflictTitle =
    editState.status === 'expired'
      ? 'Edit not applied — idempotency key expired'
      : editState.status === 'conflict' &&
          editState.code === 'idempotency_payload_mismatch'
        ? 'Edit conflict — idempotency key reused'
        : 'Edit conflict';

  const conflictDetail =
    editState.status === 'conflict' && editState.code === 'revision_conflict'
      ? matchingLatestCell !== null
        ? `The current server value is ${
            matchingLatestCell.value === null
              ? 'missing'
              : JSON.stringify(matchingLatestCell.value)
          } (revision ${matchingLatestCell.valueRevision}). Your edit was not applied.`
        : 'The current server value could not be read back, so overwriting is unavailable. Reload the latest value, then edit again. Your edit was not applied.'
      : editState.status === 'expired'
        ? 'The server never executed this write; expired keys are never silently re-executed. Start a new edit to save your change with a fresh key.'
        : editState.status === 'conflict'
          ? 'This idempotency key was already used with a different payload. Your edit was not applied; save it as a new edit with a fresh key.'
          : undefined;

  return (
    <>
      <h1 className="page-title" ref={headingRef} tabIndex={-1}>
        Translations: {namespace}
      </h1>
      <p>
        <a
          href={environmentPath(application, environment)}
          onClick={(event) =>
            navigate(event, environmentPath(application, environment))
          }
        >
          Environment {environment}
        </a>{' '}
        — application {application}, namespace {namespace}
      </p>
      <FilterBar
        languages={columns}
        values={filters}
        onChange={setFilters}
        onApply={() => setAppliedFilters(filters)}
        // R2 FIX-3: filters pause while an edit session is active — applying
        // one mid-edit could unmount the edited row, orphan the session, and
        // silently lose the editor-local draft. The bar explains the pause.
        disabled={editState.status !== 'idle'}
      />
      {editState.status === 'conflict' || editState.status === 'expired' ? (
        <ConflictAlert
          title={conflictTitle}
          message={editState.message}
          detail={conflictDetail}
          actions={conflictActions()}
          onCancel={() => dispatch({ type: 'cancel' })}
        />
      ) : null}
      {editState.status === 'idle' && editState.notice !== null ? (
        <StatusMessage message={editState.notice} />
      ) : null}
      {/* R3 FIX-1: the persistent grid region. It survives the table
          unmounting (empty result set, failed reload), and owns focus
          tracking plus the general rescue, so focus never drops to the body
          when the grid's own re-renders remove the focused element. */}
      <div
        className="grid-region"
        ref={gridRegionRef}
        aria-busy={staleGrid || undefined}
        onFocus={(event) => {
          lastFocusedElement.current = event.target as HTMLElement;
        }}
      >
        {grid.error !== null ? (
          // R4 item 8: the grid error state offers Retry — re-applying
          // unchanged filters would not retrigger the load (the loader deps
          // are unchanged), but Retry bumps the loader generation.
          <LoadError
            message={grid.error}
            focusRef={errorRef}
            onRetry={grid.reload}
          />
        ) : null}
        {staleGrid ? (
          <p role="status" className="grid-pending">
            Updating results…
          </p>
        ) : null}
        {grid.loading && grid.data === null ? (
          <p role="status">Loading translations…</p>
        ) : null}
        {grid.data !== null && rows.length === 0 ? (
          <p role="status" tabIndex={-1} ref={emptyRef} className="grid-empty">
            No translation keys match the current filters.
          </p>
        ) : null}
        {grid.data !== null && rows.length > 0 ? (
          <TranslationTable
            rows={rows}
            columns={visibleColumns}
            caption={`Translations for ${namespace} in ${environment}`}
            editState={editState}
            dispatch={dispatch}
            freshKey={freshKey}
            sourceLocale={sourceLocale}
            // R2 FIX-2: the row page resets only when the applied filter set
            // changes; a post-save reload keeps the reader's place.
            filterResetKey={filterResetKey}
            // R3 FIX-1/FIX-3: page-owned focus tracking and the stale-grid
            // interaction lock.
            focusTrackingRef={lastFocusedElement}
            interactionDisabled={staleGrid}
            focusFallbackRef={headingRef}
          />
        ) : null}
      </div>
    </>
  );
}

// ---------------------------------------------------------------------------
// P4-008 diff/copy/replace review workspace (CLT-003, CLT-006, DFF-004,
// API-008). The page drives the receipt-bound preview family end to end:
// preview issuance with a fresh ULID key, paginated inspection with
// partial-values reassembly (contract item (b)), the full export, apply with
// X-I18N-Receipt + ULID key and replay/409/410 handling, and the authorized
// REST snapshot refresh (conditional GET, If-None-Match/304/200). Every
// transition that replaces or disables the focused content moves focus
// deliberately per the pure reviewFocusTarget mapping (alert on failure,
// status on success, result heading after a preview, in-flight status while
// previewing/applying, setup heading on a fresh review), plus the R3 FIX-1
// general rescue for unmounts — never to the document body (WCAG 2.4.3).
// Rendered rows are bounded by a visible window with memoized row components
// (F-5); the full export renders as inspectable content (F-3). All change
// meaning is carried as TEXT (ChangeBadge words), never color-only
// (WCAG 1.4.1).
// ---------------------------------------------------------------------------

/** REVIEW_PAGE_SIZES are the selectable details page sizes; 2 exists so the
 *  e2e suites can force a key's cells across a page boundary and prove the
 *  partial-values reassembly through the real bundle. */
const REVIEW_PAGE_SIZES = [2, 10, 100] as const;

interface ReviewLoadData {
  environments: Environment[];
  namespaces: Namespace[];
  languages: Language[];
}

/** SnapshotState is the held authorized REST snapshot (D-8): the exact body
 *  bytes, the ETag for the conditional refresh, and the content revision. */
interface SnapshotState {
  body: string;
  etag: string;
  contentRevision: string;
}

/** errorMessageOf renders one caught unknown as display text. */
function errorMessageOf(error: unknown): string {
  return error instanceof Error ? error.message : 'the request failed';
}

/** environmentsByPosition returns the environments sorted by ascending
 *  position (the immediate-predecessor order, DFF-003). */
function environmentsByPosition(environments: Environment[]): Environment[] {
  return [...environments].sort((a, b) => a.position - b.position);
}

/** sessionOfState returns the session of a settled review state — the pure
 *  render-path accessor (derived from the reducer state itself, never from a
 *  ref, so a commit always renders its own state). */
function sessionOfState(state: ReviewState): ReviewSession | null {
  switch (state.status) {
    case 'reviewing':
    case 'applying':
    case 'applied':
    case 'retryable':
    case 'stale':
    case 'mismatch':
    case 'expired':
      return state.session;
    default:
      return null;
  }
}

export function EnvironmentReviewPage({
  api,
  application,
  environment,
  headingRef,
  navigate,
  freshKey,
}: PageCommonProps & { application: string; environment: string }) {
  const load = useAsync<ReviewLoadData>(async () => {
    const [environments, namespaces, languages] = await Promise.all([
      api.listEnvironments(application),
      api.listNamespaces(application),
      api.listLanguages(application),
    ]);
    return { environments, namespaces, languages };
  }, [api, application, environment]);

  const [kind, setKind] = useState<'diff' | 'copy' | 'exact-replace'>('diff');
  const [sourceSlug, setSourceSlug] = useState<string>('');
  const [targetSlug, setTargetSlug] = useState<string>(environment);
  const [pageSize, setPageSize] = useState<number>(100);
  const [desiredText, setDesiredText] = useState<string>('');
  const [desiredError, setDesiredError] = useState<string | null>(null);
  const [desiredBusy, setDesiredBusy] = useState(false);
  const [detailsBusy, setDetailsBusy] = useState(false);
  const [detailsError, setDetailsError] = useState<string | null>(null);
  const [keysBusy, setKeysBusy] = useState(false);
  const [keysError, setKeysError] = useState<string | null>(null);
  const [exportDoc, setExportDoc] = useState<ReviewExportDocument | null>(null);
  const [exportError, setExportError] = useState<string | null>(null);
  const [snapshot, setSnapshot] = useState<SnapshotState | null>(null);
  const [snapshotNotice, setSnapshotNotice] = useState<string | null>(null);
  const [snapshotError, setSnapshotError] = useState<string | null>(null);
  const [snapshotBusy, setSnapshotBusy] = useState(false);

  const [state, dispatch] = useReducer(reviewReducer, REVIEW_IDLE);
  const stateRef = useRef<ReviewState>(state);
  useEffect(() => {
    stateRef.current = state;
  }, [state]);

  const alertRef = useRef<HTMLDivElement>(null);
  const statusRef = useRef<HTMLParagraphElement>(null);
  const reviewHeadingRef = useRef<HTMLHeadingElement>(null);
  const setupHeadingRef = useRef<HTMLHeadingElement>(null);
  const previewingStatusRef = useRef<HTMLParagraphElement>(null);
  const applyingStatusRef = useRef<HTMLParagraphElement>(null);
  const previousStatusRef = useRef(state.status);
  // F-4 (R3 FIX-1 mirror): the element that most recently held focus inside
  // the review regions, tracked so the rescue below can tell "focus fell to
  // the body because our re-render disabled/unmounted it" apart from a
  // deliberate focus somewhere else.
  const lastFocusedElement = useRef<HTMLElement | null>(null);

  // Deliberate focus management on every state transition that replaces or
  // disables the focused content (F-4): the pure reviewFocusTarget mapping
  // names the target — failures take focus in the assertive alert, a success
  // in the status message, a completed preview in the result heading, an
  // in-flight preview/apply in its status paragraph (the clicked button
  // disables or unmounts on those transitions), and a fresh review (→idle,
  // which unmounts the result section and its alerts) in the setup heading.
  // Focus never drops to the document body (WCAG 2.4.3).
  useEffect(() => {
    const previous = previousStatusRef.current;
    previousStatusRef.current = state.status;
    if (previous === state.status) {
      return;
    }
    switch (reviewFocusTarget(state.status, previous)) {
      case 'alert':
        alertRef.current?.focus();
        break;
      case 'applied-status':
        statusRef.current?.focus();
        break;
      case 'applying-status':
        applyingStatusRef.current?.focus();
        break;
      case 'previewing-status':
        previewingStatusRef.current?.focus();
        break;
      case 'review-heading':
        reviewHeadingRef.current?.focus();
        break;
      case 'setup-heading':
        setupHeadingRef.current?.focus();
        break;
      case 'none':
        break;
    }
  }, [state.status]);

  // F-4 general focus rescue (the TranslationsPage R3 FIX-1 pattern): after
  // every commit, when the element that held focus inside the review regions
  // became unfocusable (unmounted or disabled) and focus fell to the body,
  // move it to the contextual target. A connected, enabled, deliberately
  // focused element is never stolen from (R3 FIX-3).
  useEffect(() => {
    const element = lastFocusedElement.current;
    if (element === null) {
      return;
    }
    const focusable = element.isConnected && !element.hasAttribute('disabled');
    if (focusable) {
      return;
    }
    lastFocusedElement.current = null;
    const active = document.activeElement;
    if (active === null || active === document.body) {
      const target =
        alertRef.current ??
        statusRef.current ??
        reviewHeadingRef.current ??
        setupHeadingRef.current ??
        headingRef.current;
      target?.focus();
    }
  });

  /** trackFocus records the element that received focus inside a review
   *  region (React's onFocus bubbles like focusin) — the rescue above reads
   *  it after each commit. */
  function trackFocus(event: { target: EventTarget | null }): void {
    lastFocusedElement.current = event.target as HTMLElement | null;
  }

  // The held-snapshot mirror: refreshSnapshot and the post-apply trigger in
  // executeApply read the latest held snapshot through this ref (updated
  // after each commit), never through a render closure — so both are correct
  // from any caller (fix-round minor: the removed status effect's
  // eslint-disable rationale claimed a stability the closure did not have).
  const snapshotRef = useRef(snapshot);
  useEffect(() => {
    snapshotRef.current = snapshot;
  }, [snapshot]);

  const data = load.data;
  const orderedEnvironments = useMemo(
    () => (data === null ? [] : environmentsByPosition(data.environments)),
    [data],
  );
  const targetEnvironment = orderedEnvironments.find(
    (candidate) => candidate.environmentSlug === targetSlug,
  );
  const predecessor = useMemo(() => {
    if (targetEnvironment === undefined) {
      return undefined;
    }
    return orderedEnvironments.find(
      (candidate) => candidate.position === targetEnvironment.position - 1,
    );
  }, [orderedEnvironments, targetEnvironment]);

  /** currentSession returns the session of a settled review state as of the
   *  latest committed render — for event handlers and async flows only (the
   *  ref updates in an effect after each commit; the RENDER path must use
   *  sessionOfState(state) instead, never this ref). */
  function currentSession(): ReviewSession | null {
    return sessionOfState(stateRef.current);
  }

  /** freshEnvironments returns the application's environments sorted by
   *  position from a FRESH read. Every preview declares its expected
   *  revisions from this fresh read — never from the mounted list — so a
   *  fresh review after an apply (which advanced the target revision)
   *  declares the current basis instead of a stale one (DFF-004: a stale
   *  declaration is a recorded 409 revision_conflict). */
  async function freshEnvironments(): Promise<Environment[]> {
    const environments = await api.listEnvironments(application);
    return environmentsByPosition(environments);
  }

  /** issuePreview runs the first-page preview issuance of the selected
   *  kind and returns the outcome plus the exact desired-state bytes (the
   *  exact-replace apply must reuse these bytes). */
  async function issuePreview(): Promise<{
    outcome: PreviewOutcome;
    desiredPayload: string | null;
    sourceEnvironment: string | null;
    targetEnvironmentSlug: string;
  }> {
    if (data === null) {
      throw new Error('the review workspace is still loading');
    }
    if (kind === 'diff') {
      // The fresh revision read (see freshEnvironments) happens only in the
      // branches that declare revisions (fix-round minor: the exact-replace
      // branch sends no revisions, so it must not pay for the read).
      const environments = await freshEnvironments();
      const source = environments.find(
        (candidate) => candidate.environmentSlug === sourceSlug,
      );
      const target = environments.find(
        (candidate) => candidate.environmentSlug === targetSlug,
      );
      if (source === undefined || target === undefined) {
        throw new Error('pick a source and a target environment');
      }
      const outcome = await api.previewDiff(
        application,
        {
          sourceEnvironmentSlug: source.environmentSlug,
          targetEnvironmentSlug: target.environmentSlug,
          sourceContentRevision: source.contentRevision,
          targetContentRevision: target.contentRevision,
          structureRevision: target.structureRevision,
        },
        { limit: pageSize },
        { idempotencyKey: freshKey() },
      );
      return {
        outcome,
        desiredPayload: null,
        sourceEnvironment: source.environmentSlug,
        targetEnvironmentSlug: target.environmentSlug,
      };
    }
    if (kind === 'copy') {
      const environments = await freshEnvironments();
      const target = environments.find(
        (candidate) => candidate.environmentSlug === environment,
      );
      const source =
        target === undefined
          ? undefined
          : environments.find(
              (candidate) => candidate.position === target.position - 1,
            );
      if (target === undefined || source === undefined) {
        throw new Error(
          `environment ${environment} has no immediate predecessor to copy from`,
        );
      }
      const outcome = await api.previewPreviousCopy(
        application,
        environment,
        {
          sourceContentRevision: source.contentRevision,
          targetContentRevision: target.contentRevision,
          structureRevision: target.structureRevision,
        },
        { limit: pageSize },
        { idempotencyKey: freshKey() },
      );
      return {
        outcome,
        desiredPayload: null,
        sourceEnvironment: source.environmentSlug,
        targetEnvironmentSlug: environment,
      };
    }
    // exact-replace: parse the textarea and re-serialize canonically
    // (D-5): formatting-only edits stay safe while the payload hash binds
    // the exact sent bytes. Parse failures surface accessibly and nothing
    // is sent.
    let parsed: unknown;
    try {
      parsed = JSON.parse(desiredText);
    } catch {
      throw new Error(
        'the desired state is not valid JSON — fix the textarea and run the preview again (nothing was sent)',
      );
    }
    const bytes = canonicalStringify(parsed);
    const outcome = await api.previewExactReplace(
      application,
      environment,
      bytes,
      { limit: pageSize },
      { idempotencyKey: freshKey() },
    );
    return {
      outcome,
      desiredPayload: bytes,
      sourceEnvironment: null,
      targetEnvironmentSlug: environment,
    };
  }

  async function runPreview(): Promise<void> {
    dispatch({ type: 'preview-started' });
    setExportDoc(null);
    setExportError(null);
    setDetailsError(null);
    setKeysError(null);
    try {
      const {
        outcome,
        desiredPayload,
        sourceEnvironment,
        targetEnvironmentSlug,
      } = await issuePreview();
      if (outcome.replayed || outcome.receipt === null) {
        // API-008: a replayed preview carries no receipt token — the session
        // cannot be recovered through the same key; offer a fresh preview.
        dispatch({
          type: 'preview-failed',
          message:
            'The server replayed a recorded preview for this idempotency key and never returns the receipt token, so this review session cannot be recovered. Run a fresh preview (a fresh key is generated).',
        });
        return;
      }
      const session: ReviewSession = {
        kind,
        receipt: outcome.receipt,
        expiresAt: outcome.expiresAt,
        validitySeconds: outcome.validitySeconds,
        summary: outcome.summary ?? {
          creations: 0,
          deletions: 0,
          modifications: 0,
          unchanged: 0,
        },
        details: outcome.details,
        nextCursor: outcome.nextCursor,
        keys: [],
        keysNextCursor: null,
        changeSetHash: outcome.changeSetHash,
        sourceContentRevision: outcome.sourceContentRevision,
        targetContentRevision: outcome.targetContentRevision,
        structureRevision: outcome.structureRevision,
        desiredPayload,
        sourceEnvironment,
        targetEnvironment: targetEnvironmentSlug,
      };
      dispatch({ type: 'preview-succeeded', session });
    } catch (error) {
      dispatch({
        type: 'preview-failed',
        message: errorMessageOf(error),
      });
    }
  }

  /** loadMoreDetails loads the next details page. The diff family continues
   *  on the receipt-bound GET review routes; copy/exact-replace
   *  continuations RE-SEND the preview body with the cursor, the receipt,
   *  and a FRESH ULID key (the query differs, so the payload hash differs)
   *  and adopt the re-issued receipt (D-6). */
  async function loadMoreDetails(): Promise<void> {
    const session = currentSession();
    if (session === null || session.nextCursor === null) {
      return;
    }
    setDetailsBusy(true);
    setDetailsError(null);
    try {
      if (session.kind === 'diff') {
        const page = await api.reviewValuePage(
          application,
          {
            source: session.sourceEnvironment ?? '',
            target: session.targetEnvironment,
            limit: pageSize,
            cursor: session.nextCursor,
          },
          session.receipt,
        );
        dispatch({
          type: 'details-loaded',
          page: page.items,
          nextCursor: page.nextCursor,
        });
      } else if (session.kind === 'copy') {
        const outcome = await api.previewPreviousCopy(
          application,
          session.targetEnvironment,
          {
            sourceContentRevision: session.sourceContentRevision ?? '',
            targetContentRevision: session.targetContentRevision,
            structureRevision: session.structureRevision,
          },
          { limit: pageSize, cursor: session.nextCursor },
          { idempotencyKey: freshKey(), receipt: session.receipt },
        );
        if (outcome.replayed || outcome.receipt === null) {
          throw new Error(
            'the continuation replayed a recorded page and returned no receipt — run a fresh preview',
          );
        }
        dispatch({
          type: 'details-loaded',
          page: outcome.details,
          nextCursor: outcome.nextCursor,
          receipt: outcome.receipt,
          expiresAt: outcome.expiresAt,
        });
      } else {
        const outcome = await api.previewExactReplace(
          application,
          session.targetEnvironment,
          session.desiredPayload ?? '',
          { limit: pageSize, cursor: session.nextCursor },
          { idempotencyKey: freshKey(), receipt: session.receipt },
        );
        if (outcome.replayed || outcome.receipt === null) {
          throw new Error(
            'the continuation replayed a recorded page and returned no receipt — run a fresh preview',
          );
        }
        dispatch({
          type: 'details-loaded',
          page: outcome.details,
          nextCursor: outcome.nextCursor,
          receipt: outcome.receipt,
          expiresAt: outcome.expiresAt,
        });
      }
    } catch (error) {
      setDetailsError(errorMessageOf(error));
    } finally {
      setDetailsBusy(false);
    }
  }

  /** loadMoreKeys loads the next key-summary page (diff family only — the
   *  receipt-bound keys route expects a previewDiff-bound receipt). Failures
   *  surface in the KEYS error slot, not the value-details slot (fix-round
   *  ux minor: a keys-route failure must not misattribute itself to the
   *  details section). */
  async function loadMoreKeys(): Promise<void> {
    const session = currentSession();
    if (session === null || session.kind !== 'diff') {
      return;
    }
    setKeysBusy(true);
    setKeysError(null);
    try {
      const page = await api.reviewKeyPage(
        application,
        {
          source: session.sourceEnvironment ?? '',
          target: session.targetEnvironment,
          limit: pageSize,
          cursor: session.keysNextCursor ?? undefined,
        },
        session.receipt,
      );
      dispatch({
        type: 'keys-loaded',
        page: page.items,
        nextCursor: page.nextCursor,
      });
    } catch (error) {
      setKeysError(errorMessageOf(error));
    } finally {
      setKeysBusy(false);
    }
  }

  /** loadFullExport loads the receipt-bound complete diff export (diff
   *  family only). */
  async function loadFullExport(): Promise<void> {
    const session = currentSession();
    if (session === null || session.kind !== 'diff') {
      return;
    }
    setExportError(null);
    try {
      const document = await api.reviewExport(
        application,
        {
          source: session.sourceEnvironment ?? '',
          target: session.targetEnvironment,
        },
        session.receipt,
      );
      setExportDoc(document);
    } catch (error) {
      setExportError(errorMessageOf(error));
    }
  }

  /** executeApply sends the apply of one session with the given key. The
   *  copy apply body and the exact-replace payload are the EXACT canonical
   *  bytes (CJSONv1) — the server hashes the wire bytes. */
  async function executeApply(
    session: ReviewSession,
    idempotencyKey: string,
  ): Promise<void> {
    try {
      let outcome: ApplyOutcome;
      if (session.kind === 'copy') {
        outcome = await api.applyPreviousCopy(
          application,
          session.targetEnvironment,
          canonicalStringify(copyApplyBody(session)),
          { idempotencyKey, receipt: session.receipt },
        );
      } else if (session.kind === 'exact-replace') {
        outcome = await api.applyExactReplace(
          application,
          session.targetEnvironment,
          session.desiredPayload ?? '',
          { idempotencyKey, receipt: session.receipt },
        );
      } else {
        return;
      }
      dispatch({
        type: 'apply-succeeded',
        replayed: outcome.replayed,
        originalStatus: outcome.originalStatus,
        operation: outcome.operation,
      });
      // D-8: a successful apply refreshes the authorized REST snapshot —
      // UNCONDITIONALLY (fix-round minor: the old status effect was a silent
      // no-op when no snapshot was held). The conditional GET when an ETag
      // is held, a full GET otherwise. The trigger lives here — not in a
      // status effect — so it fires exactly once per accepted apply and
      // needs no eslint-disable.
      if (snapshotRef.current !== null) {
        void refreshSnapshot();
      } else {
        void loadSnapshot();
      }
    } catch (error) {
      dispatch({
        type: 'apply-failed',
        failure: classifyApplyFailure(error),
      });
    }
  }

  function onApply(): void {
    const current = stateRef.current;
    const session = sessionOfState(current);
    if (session === null) {
      return;
    }
    const key = freshKey();
    const action: ReviewAction = { type: 'apply-started', freshKey: key };
    // Gate the HTTP on the reducer ACCEPTING the transition (fix-round ux
    // minor): the pure reducer runs over the latest committed state, so the
    // check has no ref lag — a refused transition fires no request.
    if (reviewReducer(current, action).status !== 'applying') {
      return;
    }
    dispatch(action);
    void executeApply(session, key);
  }

  function onRetryApply(): void {
    const current = stateRef.current;
    if (current.status !== 'retryable') {
      return;
    }
    const action: ReviewAction = { type: 'retry-apply' };
    if (reviewReducer(current, action).status !== 'applying') {
      return;
    }
    // Retry resends the IDENTICAL request: same key, same session payload.
    dispatch(action);
    void executeApply(current.session, current.idempotencyKey);
  }

  function onApplyWithFreshKey(): void {
    const current = stateRef.current;
    if (current.status !== 'expired') {
      return;
    }
    // 410 recovery: the KEY's record expired, not the session — re-apply
    // the same session with a FRESH ULID (never a silent re-execution).
    const key = freshKey();
    const action: ReviewAction = { type: 'apply-started', freshKey: key };
    if (reviewReducer(current, action).status !== 'applying') {
      return;
    }
    dispatch(action);
    void executeApply(current.session, key);
  }

  function onFreshReview(): void {
    dispatch({ type: 'fresh-review' });
    setExportDoc(null);
    setExportError(null);
    setDetailsError(null);
    setKeysError(null);
  }

  /** assembleDesiredState builds the complete desired-state document of the
   *  target environment from its current grid and canonically serializes it
   *  into the editable textarea (D-5). The per-namespace cell fetches run
   *  through the bounded-parallel pool (F-6: no serial waterfall, no
   *  spread-push RangeError at scale). */
  async function assembleDesiredState(): Promise<void> {
    if (data === null) {
      return;
    }
    setDesiredBusy(true);
    setDesiredError(null);
    try {
      const environments = await freshEnvironments();
      const target = environments.find(
        (candidate) => candidate.environmentSlug === environment,
      );
      if (target === undefined) {
        throw new Error(`environment ${environment} is not listed`);
      }
      const cells: Cell[] = await collectNamespaceCells(
        data.namespaces.map((namespace) => namespace.namespaceSlug),
        (namespaceSlug) =>
          api.listCells(application, environment, namespaceSlug),
        DESIRED_STATE_FETCH_CONCURRENCY,
      );
      const document = buildDesiredState({
        application,
        environment,
        expectedContentRevision: target.contentRevision,
        expectedStructureRevision: target.structureRevision,
        locales: [...data.languages]
          .sort((a, b) => a.position - b.position)
          .map((language) => language.locale),
        namespaceSlugs: data.namespaces.map(
          (namespace) => namespace.namespaceSlug,
        ),
        cells: cells.map((cell) => ({
          namespaceSlug: cell.namespaceSlug,
          translationKey: cell.translationKey,
          locale: cell.locale,
          value: cell.value,
        })),
      });
      setDesiredText(canonicalStringify(document));
    } catch (error) {
      setDesiredError(errorMessageOf(error));
    } finally {
      setDesiredBusy(false);
    }
  }

  /** loadSnapshot downloads the authorized REST snapshot and holds its ETag
   *  for the conditional refresh (D-8). */
  async function loadSnapshot(): Promise<void> {
    setSnapshotBusy(true);
    setSnapshotError(null);
    try {
      const result = await api.exportEnvironment(
        application,
        environment,
        'canonical-json',
      );
      setSnapshot({
        body: result.body,
        etag: result.etag,
        contentRevision: result.contentRevision,
      });
      setSnapshotNotice(
        `Snapshot loaded at content revision ${result.contentRevision}.`,
      );
    } catch (error) {
      setSnapshotError(errorMessageOf(error));
    } finally {
      setSnapshotBusy(false);
    }
  }

  /** refreshSnapshot issues the conditional GET with the held ETag: 304
   *  means the snapshot is unchanged, 200 replaces the local snapshot. It
   *  reads the held snapshot through the ref, so it is correct from any
   *  caller — the manual button and the post-apply trigger in executeApply
   *  alike. */
  async function refreshSnapshot(): Promise<void> {
    const held = snapshotRef.current;
    if (held === null) {
      return;
    }
    setSnapshotBusy(true);
    setSnapshotError(null);
    try {
      const outcome = await api.exportEnvironmentConditional(
        application,
        environment,
        'canonical-json',
        held.etag,
      );
      if (outcome.notModified) {
        setSnapshotNotice(
          `Snapshot unchanged at content revision ${held.contentRevision} (the server answered 304 Not Modified).`,
        );
      } else if (outcome.result !== null) {
        setSnapshot({
          body: outcome.result.body,
          etag: outcome.result.etag,
          contentRevision: outcome.result.contentRevision,
        });
        setSnapshotNotice(
          `Snapshot updated to content revision ${outcome.result.contentRevision}.`,
        );
      }
    } catch (error) {
      setSnapshotError(errorMessageOf(error));
    } finally {
      setSnapshotBusy(false);
    }
  }

  const busy =
    state.status === 'previewing' || state.status === 'applying' || desiredBusy;
  // The render path derives the session from the reducer state itself — a
  // ref read here would lag one commit behind and never re-render.
  const session = sessionOfState(state);

  // Inspection is deterministically rejected in the settled states where the
  // receipt can no longer serve it (fix-round ux minor): a successful apply
  // CONSUMES the receipt and a stale receipt is already rejected — the
  // server answers 409 receipt_stale (server-proven). The controls disable
  // with an explanatory cue instead of producing raw unguided 409s; the
  // reducer refuses the details-loaded/keys-loaded transitions there too.
  const inspectionBlocked =
    state.status === 'applied' || state.status === 'stale';

  // The 410 alert compares the session receipt's expiry against now
  // (fix-round ux minor): under the default retention (400-day idempotency
  // records vs the fixed 900-second receipt validity) a genuine key-record
  // expiry implies the receipt is long expired too — the alert must not
  // claim the session is still valid unconditionally. The comparison is a
  // UX cue only; the server remains authoritative (an expired receipt still
  // answers 409 receipt_expired → the stale alert).
  const expiredReceiptStillValid =
    state.status === 'expired' &&
    new Date(state.session.expiresAt).getTime() > Date.now();

  return (
    <>
      <h1 className="page-title" ref={headingRef} tabIndex={-1}>
        Review {environment}
      </h1>
      <p>
        <a
          href={environmentPath(application, environment)}
          onClick={(event) =>
            navigate(event, environmentPath(application, environment))
          }
        >
          Environment {environment}
        </a>
      </p>
      {load.error !== null ? <LoadError message={load.error} /> : null}
      {load.loading && load.data === null ? (
        <p role="status">Loading review workspace…</p>
      ) : null}
      {data !== null ? (
        <>
          <section aria-labelledby="review-setup-heading" onFocus={trackFocus}>
            <h2 id="review-setup-heading" ref={setupHeadingRef} tabIndex={-1}>
              Review setup
            </h2>
            <fieldset disabled={busy}>
              <legend>Review kind</legend>
              <label>
                <input
                  type="radio"
                  name="review-kind"
                  value="diff"
                  checked={kind === 'diff'}
                  onChange={() => setKind('diff')}
                />{' '}
                Diff review
              </label>
              <label>
                <input
                  type="radio"
                  name="review-kind"
                  value="copy"
                  checked={kind === 'copy'}
                  onChange={() => setKind('copy')}
                />{' '}
                Copy from predecessor
              </label>
              <label>
                <input
                  type="radio"
                  name="review-kind"
                  value="exact-replace"
                  checked={kind === 'exact-replace'}
                  onChange={() => setKind('exact-replace')}
                />{' '}
                Exact replace
              </label>
            </fieldset>
            {kind === 'diff' ? (
              <div className="review-field">
                <p>
                  <label htmlFor="review-source">Source environment</label>{' '}
                  <select
                    id="review-source"
                    value={sourceSlug}
                    disabled={busy}
                    onChange={(event) => setSourceSlug(event.target.value)}
                  >
                    <option value="">— pick a source —</option>
                    {orderedEnvironments.map((candidate) => (
                      <option
                        key={candidate.environmentSlug}
                        value={candidate.environmentSlug}
                      >
                        {candidate.environmentSlug}
                      </option>
                    ))}
                  </select>
                </p>
                <p>
                  <label htmlFor="review-target">Target environment</label>{' '}
                  <select
                    id="review-target"
                    value={targetSlug}
                    disabled={busy}
                    onChange={(event) => setTargetSlug(event.target.value)}
                  >
                    {orderedEnvironments.map((candidate) => (
                      <option
                        key={candidate.environmentSlug}
                        value={candidate.environmentSlug}
                      >
                        {candidate.environmentSlug}
                      </option>
                    ))}
                  </select>
                </p>
              </div>
            ) : null}
            {kind === 'copy' ? (
              <p>
                The copy source is the immediate predecessor of {environment}:{' '}
                <strong>
                  {predecessor === undefined
                    ? 'none — this environment has no predecessor'
                    : predecessor.environmentSlug}
                </strong>
                .
              </p>
            ) : null}
            {kind === 'exact-replace' ? (
              <div className="review-field">
                <p>
                  <button
                    type="button"
                    onClick={() => void assembleDesiredState()}
                    disabled={busy}
                  >
                    Assemble desired state
                  </button>
                </p>
                {desiredError !== null ? (
                  <p role="alert" className="form-error">
                    {desiredError}
                  </p>
                ) : null}
                <p>
                  <label htmlFor="desired-state">
                    Desired state (canonical JSON)
                  </label>
                </p>
                <textarea
                  id="desired-state"
                  value={desiredText}
                  disabled={busy}
                  rows={12}
                  cols={80}
                  onChange={(event) => setDesiredText(event.target.value)}
                />
              </div>
            ) : null}
            <p>
              <label htmlFor="review-page-size">Details page size</label>{' '}
              <select
                id="review-page-size"
                value={String(pageSize)}
                disabled={busy}
                onChange={(event) => setPageSize(Number(event.target.value))}
              >
                {REVIEW_PAGE_SIZES.map((size) => (
                  <option key={size} value={String(size)}>
                    {size}
                  </option>
                ))}
              </select>
            </p>
            <p>
              <button
                type="button"
                onClick={() => void runPreview()}
                disabled={
                  busy ||
                  (kind === 'diff' &&
                    (sourceSlug === '' || sourceSlug === targetSlug)) ||
                  (kind === 'exact-replace' && desiredText === '')
                }
                aria-busy={state.status === 'previewing'}
              >
                Run preview
              </button>
            </p>
          </section>

          {state.status === 'previewing' ? (
            <p role="status" ref={previewingStatusRef} tabIndex={-1}>
              Running the preview…
            </p>
          ) : null}

          {session !== null &&
          (state.status === 'reviewing' ||
            state.status === 'applying' ||
            state.status === 'applied' ||
            state.status === 'retryable' ||
            state.status === 'stale' ||
            state.status === 'mismatch' ||
            state.status === 'expired') ? (
            <section
              aria-labelledby="review-result-heading"
              onFocus={trackFocus}
            >
              <h2
                id="review-result-heading"
                ref={reviewHeadingRef}
                tabIndex={-1}
              >
                Review result
              </h2>
              <p>
                Receipt expires at {session.expiresAt} (valid{' '}
                {session.validitySeconds} seconds). Change-set hash:{' '}
                <code>{session.changeSetHash}</code>
              </p>
              <ReviewSummaryCounts summary={session.summary} />
              <h3>Value details</h3>
              <WindowedDetailRows
                details={session.details}
                emptyMessage="No value-level changes in the loaded pages."
                rowNoun="detail rows"
              />
              {session.nextCursor !== null ? (
                <p className="review-partial-cue">
                  Some loaded rows may be partial — more detail pages are not
                  loaded yet. Load every page to review complete rows (and
                  before applying).
                </p>
              ) : null}
              {detailsError !== null ? (
                <p role="alert" className="form-error">
                  {detailsError}
                </p>
              ) : null}
              {session.nextCursor !== null ? (
                <p>
                  <button
                    type="button"
                    onClick={() => void loadMoreDetails()}
                    disabled={
                      detailsBusy ||
                      state.status === 'applying' ||
                      inspectionBlocked
                    }
                    aria-busy={detailsBusy}
                  >
                    Load more details
                  </button>
                </p>
              ) : null}
              {inspectionBlocked ? (
                <p className="review-inspection-cue">
                  {state.status === 'applied'
                    ? 'The receipt was consumed by the apply — further inspection requests would be rejected (409 receipt_stale). Start a fresh review to inspect again.'
                    : 'The receipt was rejected as stale — further inspection requests would be rejected (409). Start a fresh review to inspect again.'}
                </p>
              ) : null}
              {session.kind === 'diff' ? (
                <>
                  <h3>Key summaries</h3>
                  <WindowedKeyRows
                    keys={session.keys}
                    emptyMessage="No key summaries loaded yet."
                    rowNoun="key rows"
                  />
                  {keysError !== null ? (
                    <p role="alert" className="form-error">
                      {keysError}
                    </p>
                  ) : null}
                  <p>
                    {session.keysNextCursor !== null ||
                    session.keys.length === 0 ? (
                      <button
                        type="button"
                        onClick={() => void loadMoreKeys()}
                        disabled={
                          keysBusy ||
                          state.status === 'applying' ||
                          inspectionBlocked
                        }
                        aria-busy={keysBusy}
                      >
                        {session.keys.length === 0
                          ? 'Load key summaries'
                          : 'Load more key summaries'}
                      </button>
                    ) : null}
                    <button
                      type="button"
                      onClick={() => void loadFullExport()}
                      disabled={
                        state.status === 'applying' || inspectionBlocked
                      }
                    >
                      Load full export
                    </button>
                  </p>
                  {exportError !== null ? (
                    <p role="alert" className="form-error">
                      {exportError}
                    </p>
                  ) : null}
                  {exportDoc !== null ? (
                    <ReviewExportView document={exportDoc} />
                  ) : null}
                </>
              ) : null}

              {state.status === 'applying' ? (
                <p role="status" ref={applyingStatusRef} tabIndex={-1}>
                  Applying the reviewed change…
                </p>
              ) : null}
              {state.status === 'reviewing' && session.kind !== 'diff' ? (
                <>
                  <p>
                    <button
                      type="button"
                      onClick={onApply}
                      disabled={session.nextCursor !== null}
                    >
                      Apply
                    </button>
                  </p>
                  {session.nextCursor !== null ? (
                    <p className="review-apply-gate-cue">
                      Apply is disabled until every detail page is loaded — the
                      review must cover the complete change set before it is
                      applied.
                    </p>
                  ) : null}
                </>
              ) : null}
              {state.status === 'applied' ? (
                <>
                  <p
                    role="status"
                    tabIndex={-1}
                    ref={statusRef}
                    className="status-message"
                  >
                    {state.notice}
                  </p>
                  <p>
                    <button type="button" onClick={onFreshReview}>
                      Start a fresh review
                    </button>
                  </p>
                </>
              ) : null}
              {state.status === 'retryable' ? (
                <div
                  role="alert"
                  tabIndex={-1}
                  ref={alertRef}
                  className="conflict-alert review-alert"
                >
                  <h3>Apply outcome unknown</h3>
                  <p>{state.message}</p>
                  <p>
                    The request may have landed. Retry resends the identical
                    request with the same idempotency key, so a landed apply
                    replays instead of duplicating.
                  </p>
                  <div className="conflict-actions">
                    <button type="button" onClick={onRetryApply}>
                      Retry
                    </button>
                    <button type="button" onClick={onFreshReview}>
                      Start a fresh review
                    </button>
                  </div>
                </div>
              ) : null}
              {state.status === 'stale' ? (
                <div
                  role="alert"
                  tabIndex={-1}
                  ref={alertRef}
                  className="conflict-alert review-alert"
                >
                  <h3>The review is stale ({state.code})</h3>
                  <p>{state.message}</p>
                  <p>
                    A stale review can never be applied — start a fresh review
                    to re-run the preview against the current state.
                  </p>
                  <div className="conflict-actions">
                    <button type="button" onClick={onFreshReview}>
                      Start a fresh review
                    </button>
                  </div>
                </div>
              ) : null}
              {state.status === 'mismatch' ? (
                <div
                  role="alert"
                  tabIndex={-1}
                  ref={alertRef}
                  className="conflict-alert review-alert"
                >
                  <h3>Idempotency key reused with a different payload</h3>
                  <p>{state.message}</p>
                  <p>
                    The key was already recorded with different request bytes;
                    the apply was rejected and nothing was applied. Start a
                    fresh review (a fresh key is generated).
                  </p>
                  <div className="conflict-actions">
                    <button type="button" onClick={onFreshReview}>
                      Start a fresh review
                    </button>
                  </div>
                </div>
              ) : null}
              {state.status === 'expired' ? (
                <div
                  role="alert"
                  tabIndex={-1}
                  ref={alertRef}
                  className="conflict-alert review-alert"
                >
                  <h3>The idempotency key expired</h3>
                  <p>{state.message}</p>
                  <p>
                    The apply was NOT executed and is never silently
                    re-executed. The KEY's record expired (idempotency records
                    are retained 400 days by default); the review receipt is a
                    separate capability, valid 900 seconds from issuance — this
                    session's receipt expires at {state.session.expiresAt}
                    {expiredReceiptStillValid
                      ? ', which is still in the future, so the session can be applied again with a fresh key'
                      : ', which is in the past, so the session can no longer be applied'}
                    .
                  </p>
                  <div className="conflict-actions">
                    {expiredReceiptStillValid ? (
                      <button type="button" onClick={onApplyWithFreshKey}>
                        Apply with a fresh key
                      </button>
                    ) : null}
                    <button type="button" onClick={onFreshReview}>
                      Start a fresh review
                    </button>
                  </div>
                </div>
              ) : null}
            </section>
          ) : null}

          {state.status === 'error' ? (
            <div
              role="alert"
              tabIndex={-1}
              ref={alertRef}
              className="conflict-alert review-alert"
              onFocus={trackFocus}
            >
              <h3>Review failed</h3>
              <p>{state.message}</p>
              <div className="conflict-actions">
                <button type="button" onClick={onFreshReview}>
                  Start a fresh review
                </button>
              </div>
            </div>
          ) : null}

          <section aria-labelledby="snapshot-heading" onFocus={trackFocus}>
            <h2 id="snapshot-heading">Authorized REST snapshot</h2>
            <p>
              <button
                type="button"
                onClick={() => void loadSnapshot()}
                disabled={snapshotBusy}
              >
                Load snapshot
              </button>{' '}
              <button
                type="button"
                onClick={() => void refreshSnapshot()}
                disabled={snapshot === null || snapshotBusy}
              >
                Refresh snapshot
              </button>
            </p>
            {snapshotNotice !== null ? (
              <p role="status" className="status-message">
                {snapshotNotice}
              </p>
            ) : null}
            {snapshotError !== null ? (
              <p role="alert" className="form-error">
                {snapshotError}
              </p>
            ) : null}
            {snapshot !== null ? (
              <p>
                Held snapshot: content revision {snapshot.contentRevision} —{' '}
                {snapshot.body.length} bytes (the ETag is held for the
                conditional refresh).
              </p>
            ) : null}
          </section>
        </>
      ) : null}
    </>
  );
}
