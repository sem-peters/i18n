// Unit tests for the page containers (P2-010 round-1 minor: pages.tsx had no
// unit test). Static markup tests cover the loading-state semantics; the pure
// helpers (pivotRows, selectVisibleColumns) carry the grid-shaping logic and
// are tested directly. Interactive behavior is verified by the SPA driver
// suites end to end.
import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import type { ApiClient, Cell, Language } from './api';
import {
  ApplicationsPage,
  ApplicationStructurePage,
  EnvironmentPage,
  EnvironmentReviewPage,
  LoadError,
  pivotRows,
  selectVisibleColumns,
  TranslationsPage,
} from './pages';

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
  {
    locale: 'fr',
    displayName: 'French',
    custom: false,
    autoTranslationSupported: true,
    position: 2,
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

/**
 * A stub ApiClient whose methods fail loudly if called: static markup
 * rendering never runs effects, so no loader may fire during these tests.
 */
function stubApi(): ApiClient {
  const fail = (): never => {
    throw new Error('api called during static render');
  };
  return {
    login: fail,
    csrfToken: fail,
    setOnSessionExpired: () => undefined,
    listApplications: fail,
    getApplication: fail,
    listEnvironments: fail,
    listNamespaces: fail,
    listLanguages: fail,
    listCells: fail,
    getValue: fail,
    putValue: fail,
    exportEnvironment: fail,
    exportNamespace: fail,
    exportLocale: fail,
    exportNamespaceLocale: fail,
    bulkUpsert: fail,
    previewDiff: fail,
    previewPreviousCopy: fail,
    previewExactReplace: fail,
    reviewValuePage: fail,
    reviewKeyPage: fail,
    reviewExport: fail,
    applyPreviousCopy: fail,
    applyExactReplace: fail,
    exportEnvironmentConditional: fail,
  };
}

const headingRef = { current: null };
const navigate = () => undefined;
const freshKey = () => '01ARZ3NDEKTSV4RRFFQ69G5FAV';

describe('pivotRows', () => {
  it('groups cells by translation key and sorts rows by key', () => {
    const rows = pivotRows(
      [
        cell({ translationKey: 'b.key', locale: 'en', value: 'B' }),
        cell({ translationKey: 'a.key', locale: 'ar', value: null }),
        cell({ translationKey: 'b.key', locale: 'ar', value: 'ب' }),
        cell({ translationKey: 'a.key', locale: 'en', value: 'A' }),
      ],
      languages,
    );
    expect(rows.map((row) => row.key)).toEqual(['a.key', 'b.key']);
    expect(rows[0]?.cells.get('en')?.value).toBe('A');
    expect(rows[0]?.cells.get('ar')?.value).toBeNull();
    expect(rows[1]?.cells.get('ar')?.value).toBe('ب');
  });

  it('drops cells whose locale is not a visible column', () => {
    const rows = pivotRows(
      [cell({ translationKey: 'k', locale: 'de', value: 'Hallo' })],
      languages,
    );
    expect(rows).toHaveLength(0);
  });

  it('keeps a row when only some of its cells are visible columns', () => {
    const rows = pivotRows(
      [
        cell({ translationKey: 'k', locale: 'en', value: 'Hello' }),
        cell({ translationKey: 'k', locale: 'de', value: 'Hallo' }),
      ],
      [languages[0] as Language],
    );
    expect(rows).toHaveLength(1);
    expect(rows[0]?.cells.has('en')).toBe(true);
    expect(rows[0]?.cells.has('de')).toBe(false);
  });

  it('distinguishes missing (null) from present-empty ("")(DOM-009)', () => {
    const rows = pivotRows(
      [
        cell({ translationKey: 'k', locale: 'en', value: null }),
        cell({ translationKey: 'k', locale: 'ar', value: '' }),
      ],
      languages,
    );
    expect(rows[0]?.cells.get('en')?.value).toBeNull();
    expect(rows[0]?.cells.get('ar')?.value).toBe('');
  });
});

describe('selectVisibleColumns (MAJOR-5: source-locale pinning)', () => {
  it('returns every column when no locale filter is applied', () => {
    expect(selectVisibleColumns(languages, '', 'en')).toEqual(languages);
  });

  it('pins the source column next to the selected locale', () => {
    const selected = selectVisibleColumns(languages, 'ar', 'en');
    expect(selected.map((language) => language.locale)).toEqual(['en', 'ar']);
  });

  it('keeps only the source column when the source locale is selected', () => {
    const selected = selectVisibleColumns(languages, 'en', 'en');
    expect(selected.map((language) => language.locale)).toEqual(['en']);
  });

  it('still pins the source column when it is not in the language list', () => {
    const selected = selectVisibleColumns(languages, 'fr', 'de');
    expect(selected.map((language) => language.locale)).toEqual(['fr']);
  });
});

describe('LoadError (R4 item 8: the grid error state offers Retry)', () => {
  it('renders the alert without a Retry button when no onRetry is given', () => {
    const html = renderToStaticMarkup(<LoadError message="boom" />);
    expect(html).toContain('role="alert"');
    expect(html).toContain('Could not load this page: boom');
    expect(html).not.toContain('Retry');
  });

  it('renders a Retry button OUTSIDE the alert live region when onRetry is provided', () => {
    const html = renderToStaticMarkup(
      <LoadError message="boom" onRetry={() => undefined} />,
    );
    expect(html).toContain('role="alert"');
    expect(html).toContain('Retry');
    // No interactive control inside the live region (R2 coherence minor).
    const alertMatch = html.match(/<p role="alert"[^>]*>([\s\S]*?)<\/p>/);
    expect(alertMatch).not.toBeNull();
    expect(alertMatch?.[1]).not.toContain('<button');
  });
});

describe('page loading-state semantics (static markup)', () => {
  it('ApplicationsPage renders a focusable heading and a status region', () => {
    const html = renderToStaticMarkup(
      <ApplicationsPage
        api={stubApi()}
        headingRef={headingRef}
        navigate={navigate}
        freshKey={freshKey}
      />,
    );
    expect(html).toContain('<h1');
    expect(html).toContain('tabindex="-1"');
    expect(html).toContain('Applications');
    expect(html).toContain('role="status"');
    expect(html).toContain('Loading applications…');
  });

  it('ApplicationStructurePage renders a focusable heading and breadcrumb', () => {
    const html = renderToStaticMarkup(
      <ApplicationStructurePage
        api={stubApi()}
        application="acme"
        headingRef={headingRef}
        navigate={navigate}
        freshKey={freshKey}
      />,
    );
    expect(html).toContain('Application acme');
    expect(html).toContain('tabindex="-1"');
    expect(html).toContain('href="/applications"');
    expect(html).toContain('Loading structure…');
  });

  it('EnvironmentPage links back to the application', () => {
    const html = renderToStaticMarkup(
      <EnvironmentPage
        api={stubApi()}
        application="acme"
        environment="dev"
        headingRef={headingRef}
        navigate={navigate}
        freshKey={freshKey}
      />,
    );
    expect(html).toContain('Environment dev');
    expect(html).toContain('href="/applications/acme"');
    expect(html).toContain('Loading environment…');
  });

  it('TranslationsPage renders the heading, breadcrumb, and filter bar', () => {
    const html = renderToStaticMarkup(
      <TranslationsPage
        api={stubApi()}
        application="acme"
        environment="dev"
        namespace="app"
        headingRef={headingRef}
        navigate={navigate}
        freshKey={freshKey}
      />,
    );
    expect(html).toContain('Translations: app');
    expect(html).toContain('tabindex="-1"');
    // The heading is the focus fallback for unmounted edited rows (MAJOR-4).
    expect(html).toContain('href="/applications/acme/environments/dev"');
    expect(html).toContain('aria-label="Translation filters"');
    expect(html).toContain('Loading translations…');
  });

  it('EnvironmentReviewPage renders the focusable heading, breadcrumb, and loading status', () => {
    // Fix-round minor: the review page joins the per-page static-markup
    // pattern. The interactive states (setup, result, alerts, focus moves)
    // are proven by the spa_diff_copy e2e suites; the bounded/memoized row
    // components and the export view are pinned in components.test.tsx.
    const html = renderToStaticMarkup(
      <EnvironmentReviewPage
        api={stubApi()}
        application="acme"
        environment="dev"
        headingRef={headingRef}
        navigate={navigate}
        freshKey={freshKey}
      />,
    );
    expect(html).toContain('Review dev');
    expect(html).toContain('tabindex="-1"');
    expect(html).toContain('href="/applications/acme/environments/dev"');
    expect(html).toContain('role="status"');
    expect(html).toContain('Loading review workspace…');
    // No review setup renders before the workspace data loads.
    expect(html).not.toContain('Review setup');
  });
});
