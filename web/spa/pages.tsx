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
import {
  ConflictAlert,
  FilterBar,
  StatusMessage,
  TranslationTable,
  type FilterValues,
  type TableRow,
} from './components';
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
  translationTablePath,
} from './router';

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
