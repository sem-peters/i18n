import { renderToStaticMarkup } from 'react-dom/server';
import { describe, expect, it } from 'vitest';
import { App } from './App';
import { createApiClient } from './api';
import { contentFixture } from './content';
import type { LocationStore } from './router';

function locationAt(pathname: string): LocationStore {
  return {
    getSnapshot: () => pathname,
    subscribe: () => () => undefined,
    navigate: () => undefined,
  };
}

// Static-markup tests never run effects, so the stub fetch is never called.
const stubApi = createApiClient({
  fetchFn: () => Promise.reject(new Error('no network in static tests')),
});
const freshKey = () => '01ARZ3NDEKTSV4RRFFQ69G5FAV';

function renderAt(
  pathname: string,
  initialAuth?: 'checking' | 'anonymous' | 'authenticated',
): string {
  return renderToStaticMarkup(
    <App
      location={locationAt(pathname)}
      api={stubApi}
      freshKey={freshKey}
      initialAuth={initialAuth}
    />,
  );
}

describe('SPA shell', () => {
  it('renders semantic landmarks, English navigation, and a skip link', () => {
    const html = renderAt('/');
    expect(html).toContain('<header>');
    expect(html).toContain('<nav aria-label="Primary">');
    expect(html).toContain('<main id="main-content" tabindex="-1">');
    expect(html).toContain('<footer>');
    expect(html).toContain('Skip to main content');
    expect(html).toContain('href="/health"');
    expect(html).toContain('href="/applications"');
    expect(html).toContain('aria-current="page"');
  });

  it('preserves Unicode and exposes RTL language and direction', () => {
    const html = renderAt('/');
    expect(html).toContain(contentFixture.unicode);
    expect(html).toContain(contentFixture.rtl.text);
    expect(html).toContain('lang="ar"');
    expect(html).toContain('dir="rtl"');
  });

  it('renders the health route', () => {
    const html = renderAt('/health');
    expect(html).toContain('Health');
    expect(html).toContain('Client shell status:');
  });

  it('renders an escaped not-found page with a home link', () => {
    const html = renderAt('/missing-<script>');
    expect(html).toContain('Page not found');
    expect(html).toContain('Return to home');
    expect(html).toContain('&lt;script&gt;');
    expect(html).not.toContain('/missing-<script>');
  });
});

describe('authentication gate', () => {
  it('shows a session-check status while the auth probe is pending', () => {
    const html = renderAt('/applications', 'checking');
    expect(html).toContain('Checking your session');
    expect(html).toContain('role="status"');
  });

  it('shows the labelled sign-in form to anonymous users on gated routes', () => {
    const html = renderAt('/applications', 'anonymous');
    expect(html).toContain('Sign in');
    expect(html).toContain('<label');
    expect(html).toContain('type="email"');
    expect(html).toContain('type="password"');
    expect(html).toContain('href="/applications"');
  });

  it('renders the loading state for authenticated users on gated routes', () => {
    const html = renderAt('/applications', 'authenticated');
    expect(html).toContain('Applications');
    expect(html).toContain('Loading applications');
  });

  it('renders the translation-table route heading when authenticated', () => {
    const html = renderAt(
      '/applications/acme/environments/dev/namespaces/app',
      'authenticated',
    );
    expect(html).toContain('Translations: app');
    expect(html).toContain('Loading translations');
  });

  it('renders the environment review route behind the auth gate', () => {
    const anonymous = renderAt(
      '/applications/acme/environments/prod/review',
      'anonymous',
    );
    expect(anonymous).toContain('Sign in to use the translation workflows.');
    const authenticated = renderAt(
      '/applications/acme/environments/prod/review',
      'authenticated',
    );
    expect(authenticated).toContain('Review prod');
    expect(authenticated).toContain('Loading review workspace');
  });

  it('leaves public routes reachable without authentication', () => {
    const html = renderAt('/', 'anonymous');
    expect(html).toContain('i18n control plane');
    expect(html).not.toContain('Sign in to use');
  });
});
